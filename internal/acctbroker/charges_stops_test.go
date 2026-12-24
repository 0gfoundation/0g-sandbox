package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"math/rand"
	"net/http"
)

func k7Report(t *testing.T, b *Broker, windowStart int64) ([]AccountItem, ItemAnswer) {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, answers, items, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return items, answers["sbx-1"]
}

var errK1Killed = errors.New("killed between statements")

func l2Fixture(t *testing.T, now func() time.Time) (*SQLiteStore, *Broker, *l1Accounts) {
	t.Helper()
	svc := l1Service(now)
	store, br := l1Broker(t, []string{"acc-1"}, svc, alert.Nop{}, now)
	return store, br, svc
}

func ar5SpendRows(t *testing.T, s *SQLiteStore) map[string]map[string]int64 {
	t.Helper()
	rows, err := s.query(context.Background(), `SELECT account_id, day, micros FROM account_spend`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]map[string]int64{}
	for rows.Next() {
		var account, day string
		var micros int64
		if err := rows.Scan(&account, &day, &micros); err != nil {
			t.Fatal(err)
		}
		if out[account] == nil {
			out[account] = map[string]int64{}
		}
		out[account][day] = micros
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

const k1Now = int64(1800000000)

type k1Status string

const (
	k1Pending  k1Status = "pending"
	k1Settled  k1Status = "settled"
	k1Refused  k1Status = "refused"
	k1NoOutbox k1Status = "sent_none"
)

func l2BilledBySKU(items []AccountItem) map[string]AccountItem {
	out := map[string]AccountItem{}
	for _, it := range items {
		out[it.SKU] = it
	}
	return out
}

func countSKU(items []AccountItem, sku string) int {
	n := 0
	for _, it := range items {
		if it.SKU == sku {
			n++
		}
	}
	return n
}

// k7Minutes reports one minute after the other, each 5 s after it ended.
type k7Minutes struct {
	f    *usageFixture
	next int64
}

func ar5Total(s map[string]map[string]int64) int64 {
	total := int64(0)
	for _, days := range s {
		for _, m := range days {
			total += m
		}
	}
	return total
}

func newK7Minutes(t *testing.T) *k7Minutes {
	return &k7Minutes{f: newUsageFixture(t), next: 1800000000}
}

func ar5Day(unix int64) string {
	return time.Unix(unix, 0).UTC().Format("2006-01-02")
}

type ar5Accounts struct {
	*stubAccount
	mu          sync.Mutex
	decided     map[string]string
	expected    int64
	rng         *rand.Rand
	rejectFirst bool
}

func (a *ar5Accounts) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	outcomes := make([]ItemOutcome, 0, len(items))
	for n, it := range items {
		kind, ok := a.decided[it.EventID]
		if !ok {
			kind = "applied"
			if (a.rejectFirst && n == 0) || (a.rng != nil && a.rng.Intn(5) == 0) {
				kind = "rejected"
			}
			a.decided[it.EventID] = kind
		}
		if kind == "applied" {
			a.expected += it.AmountMicros
		}
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: kind})
	}
	return outcomes, nil, nil
}

func k1BoolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

type k1Totals struct {
	minutes, accountMicros, providerMicros int64
}

func k1ChargedEver(t *testing.T, s *SQLiteStore) map[string]k1Totals {
	t.Helper()
	out := map[string]k1Totals{}
	add := func(p, acc string, tt k1Totals) {
		key := p + "/" + acc
		cur := out[key]
		cur.minutes += tt.minutes
		cur.accountMicros += tt.accountMicros
		cur.providerMicros += tt.providerMicros
		out[key] = cur
	}
	rows, err := s.db.Query(`SELECT provider_app_id, account_id, minutes, account_micros, provider_micros FROM usage_days`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p, acc string
		var tt k1Totals
		if err := rows.Scan(&p, &acc, &tt.minutes, &tt.accountMicros, &tt.providerMicros); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		add(p, acc, tt)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	wrows, err := s.db.Query(`SELECT provider_app_id, account_items FROM usage_windows WHERE charged=1`)
	if err != nil {
		t.Fatal(err)
	}
	defer wrows.Close()
	for wrows.Next() {
		var p string
		var raw []byte
		if err := wrows.Scan(&p, &raw); err != nil {
			t.Fatal(err)
		}
		var items []AccountItem
		if len(raw) > 0 && string(raw) != "[]" && string(raw) != "null" {
			if err := json.Unmarshal(raw, &items); err != nil {
				t.Fatal(err)
			}
		}
		if len(items) == 0 {
			continue
		}
		tt := k1Totals{minutes: 1}
		for _, it := range items {
			tt.accountMicros += it.AmountMicros
			tt.providerMicros += it.ProviderMicros
		}
		add(p, items[0].AccountID, tt)
	}
	if err := wrows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func k1Count(t *testing.T, s *SQLiteStore, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func k1ReportMinute(t *testing.T, br *Broker, windowStart int64) int {
	t.Helper()
	raw, _ := json.Marshal(UsageReport{WindowStart: windowStart, WindowEnd: windowStart + 60, Items: []UsageItem{
		{SandboxID: "sbx-1", OrderID: "ord-1", AccountID: "acc-1", CPU: 2, MemGB: 4, DiskGB: 10, RunSecs: 60, Present: true},
	}})
	code, _, _, _, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func k1AssertCharged(t *testing.T, s *SQLiteStore, charged map[string]k1Totals) {
	t.Helper()
	got := k1ChargedEver(t, s)
	for acc, want := range charged {
		if got["prov-1/"+acc] != want {
			t.Fatalf("account %s: everything ever charged = %+v, usage_days plus the windows left = %+v",
				acc, want, got["prov-1/"+acc])
		}
	}
}

func TestD1ARestoredKeyLiftsTheMarkOnTheFiveMinuteRefresh(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	order := d1SuspendThenMark(t, f)
	cl := &clockBox{t: f.br.Now()}
	f.br.Now = cl.Now
	cl.advance(400 * time.Second)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start after the refresh: %d %s", code, body)
	}
	if v := d1UsageVerdict(t, f, order, time.Unix(1800000000, 0)); v != "continue" {
		t.Fatalf("report after the refresh: %s", v)
	}
}

func TestCodeReadingGraceAtNineAndElevenMinutes(t *testing.T) {
	for _, tc := range []struct {
		age  time.Duration
		good bool
	}{
		{9 * time.Minute, true}, {11 * time.Minute, false},
	} {
		t.Run(tc.age.String(), func(t *testing.T) {
			f := newE2Fixture(t)
			f.wired(t, "prov-1", false)
			now := time.Now()
			f.br.Now = func() time.Time { return now }
			e3Insert(t, f, "prov-1", func(l *Listing) {
				l.Admission = AdmissionAdmitted
				l.CodeReadAt = now.Add(-tc.age).Unix()
			})
			f.code.err = fmt.Errorf("scan down")
			if err := f.br.RefreshListings(context.Background()); err != nil {
				t.Fatal(err)
			}
			l, _ := f.store.GetListing(context.Background(), "prov-1")
			if tc.good {
				if l.State != ListingListed || l.RefreshNote != "" {
					t.Fatalf("the stored reading must count: state %s note %q", l.State, l.RefreshNote)
				}
			} else {
				if l.RefreshNote != noteCodeUnreadable {
					t.Fatalf("note %q, want %q", l.RefreshNote, noteCodeUnreadable)
				}
				if l.State != ListingListed {
					t.Fatalf("one passing failure must leave the state: %s", l.State)
				}
			}
		})
	}
}

func TestTheLastMinutesOfAnOrderAreTakenInEveryState(t *testing.T) {
	ctx := context.Background()
	write := func(change func(w *CheckWrite)) func(*testing.T, *SQLiteStore) {
		return func(t *testing.T, store *SQLiteStore) {
			l, err := store.GetListing(ctx, "prov-1")
			if err != nil {
				t.Fatal(err)
			}
			w := storedAs(*l)
			change(&w)
			w.State = StateOf(w.Admission, w.Suspended)
			if ok, err := store.WriteCheck(ctx, "prov-1", l.Version, w); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
	}
	for _, tc := range []struct {
		state ListingState
		into  func(*testing.T, *SQLiteStore)
	}{
		{ListingListed, func(*testing.T, *SQLiteStore) {}},
		{ListingSuspended, write(func(w *CheckWrite) { w.Suspended = true })},
		{ListingPending, write(func(w *CheckWrite) { w.Admission, w.Owner = AdmissionPending, "0xnext" })},
		{ListingStopped, func(t *testing.T, store *SQLiteStore) {
			if ok, err := store.StopListing(ctx, "prov-1", "0xadmin", "too slow", 1); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			f := newTrustFixture(t)
			l, err := f.store.GetListing(ctx, "prov-1")
			if err != nil {
				t.Fatal(err)
			}
			letIn(t, f.store, "prov-1", l.Owner, 1)
			tc.into(t, f.store)
			if l, _ = f.store.GetListing(ctx, "prov-1"); l.State != tc.state {
				t.Fatalf("it is %s", l.State)
			}
			first := time.Now().Unix()/60*60 - 180
			deleted := first + 90
			if _, _, err := f.store.CloseOrderWithDelete(ctx, "ord-1", "prov-1", "sbx-1", []byte(`{}`), deleted); err != nil {
				t.Fatal(err)
			}
			for i, closed := range []bool{false, true} {
				if code := f.postReport(first+60*int64(i), closed); code != http.StatusOK {
					t.Errorf("minute %d of an order that the customer has closed: %d", i+1, code)
				}
			}
			var charges int
			if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM account_outbox`).Scan(&charges); err != nil || charges != 2 {
				t.Errorf("%d charges, %v, want one for each of the two minutes", charges, err)
			}
		})
	}
}

func TestGMatrixWhoPaysTheChargeOfTheNextPass(t *testing.T) {
	f, appKey, appAddr := g3GranteeFixture(t, "create")
	_ = appAddr
	path := "/api/sandbox?on_behalf_of=" + f.addr
	body := createBody(f, nil)
	hdr := g2Sign(t, f, http.MethodPost, path, body, appKey, "", nil)
	code, resp := g2Call(t, f, http.MethodPost, path, body, hdr)
	if code != http.StatusOK {
		t.Fatalf("grantee create: %d %s", code, resp)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o := orders[len(orders)-1]
	ordered := f.br.Now()
	f.br.Now = func() time.Time { return ordered.Add(time.Minute) }
	rep := map[string]any{
		"window_start": f.br.Now().Unix() - 60,
		"window_end":   f.br.Now().Unix(),
		"items": []map[string]any{{
			"sandbox_id": o.SandboxID, "order_id": o.ID, "account_id": o.AccountID,
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 45, "present": true, "closed": false,
		}},
	}
	raw, _ := json.Marshal(rep)
	c2, _, answers, i2, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || c2 != http.StatusOK {
		t.Fatalf("usage %d %v %v", c2, answers, err)
	}
	if len(i2) != 3 {
		t.Fatalf("items %v", i2)
	}
	for _, it := range i2 {
		if it.KeyID != f.addr || it.PrincipalID != "pr-1" || it.AccountID != "acc-1" {
			t.Fatalf("the minute is charged to %+v", it)
		}
	}
	if o.OrderedBy != appAddr || o.OrderedByApp != "attestor" || o.ForKey != f.addr {
		t.Fatalf("the order lost its orderer: %+v", o)
	}
}

func TestAReportOfAMinuteOlderThanAProviderKeepsIsRefused(t *testing.T) {
	f := newUsageFixture(t)
	if _, err := f.store.db.Exec(`UPDATE listings SET first_listed_at=1`); err != nil {
		t.Fatal(err)
	}
	if code := k1ReportMinute(t, f.br, k1Now-6*3600-600); code != 200 {
		t.Fatalf("a minute of six hours and ten minutes ago answered %d, want 200", code)
	}
	if code := k1ReportMinute(t, f.br, k1Now-6*3600-660); code != 400 {
		t.Fatalf("a minute older than that answered %d, want 400: a deleted minute could be charged again", code)
	}
}

func TestWhatWasChargedReachesTheDayWhenItsMinutesGo(t *testing.T) {
	f := newUsageFixture(t)
	account := &r4P7Account{}
	f.br.Accounts = account
	for _, ago := range []int64{180, 120, 60} {
		if code := k1ReportMinute(t, f.br, k1Now-ago); code != 200 {
			t.Fatalf("report answered %d", code)
		}
	}
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	want := k1Totals{minutes: 2}
	for _, it := range account.seen {
		if it.WindowStart != k1Now-60 {
			want.accountMicros += it.AmountMicros
			want.providerMicros += it.ProviderMicros
		}
	}
	if want.accountMicros == 0 {
		t.Fatal("the account was charged nothing")
	}
	f.br.Now = func() time.Time { return time.Unix(k1Now+31*86400, 0) }
	if err := f.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	var got k1Totals
	if err := f.store.db.QueryRow(`SELECT COALESCE(SUM(minutes),0), COALESCE(SUM(account_micros),0), COALESCE(SUM(provider_micros),0) FROM usage_days`).
		Scan(&got.minutes, &got.accountMicros, &got.providerMicros); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("after a month the day holds %+v of the minutes that were charged, want %+v", got, want)
	}
}

func (m *k7Minutes) serve(t *testing.T, serve bool, reason string) {
	t.Helper()
	if err := m.f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Serve: serve, Reason: reason, RefreshedAt: m.next}); err != nil {
		t.Fatal(err)
	}
}

// billed says for each of the next n minutes whether its run seconds were billed.
func (m *k7Minutes) billed(t *testing.T, n int, verdict string) string {
	t.Helper()
	out := ""
	for i := 0; i < n; i++ {
		at := m.next + 65
		m.f.br.Now = func() time.Time { return time.Unix(at, 0) }
		items, answer := k7Report(t, m.f.br, m.next)
		if answer.Verdict != verdict || countSKU(items, "sandbox.disk") != 1 {
			t.Fatalf("minute %d answered %+v, want %s and its disk billed: %+v", i, answer, verdict, items)
		}
		out += map[int]string{0: "-", 1: "x"}[countSKU(items, "sandbox.cpu")]
		m.next += 60
	}
	return out
}

func TestK7ProviderPaidAtMostFiveMinutesPastAStop(t *testing.T) {
	m := newK7Minutes(t)
	rec := &recordingAlerter{}
	m.f.br.SetAlerter(rec)
	m.serve(t, false, "over_budget")
	// Told 5 s after the end of the first minute, when the second had begun.
	if got := m.billed(t, 10, "stop"); got != "xx"+"xxxxx"+"---" {
		t.Fatalf("minutes past a stop: %s", got)
	}
	if n := len(rec.ofKind(alert.KindProviderIgnoresStop)); n != 1 {
		t.Fatalf("alerts for a provider ignoring stop = %d, want 1", n)
	}
	m.serve(t, true, "")
	if got := m.billed(t, 1, "continue"); got != "x" {
		t.Fatal("run seconds did not come back after the top-up")
	}
	m.serve(t, false, "over_budget")
	if got := m.billed(t, 9, "stop"); got != "xx"+"xxxxx"+"--" {
		t.Fatalf("minutes past the second stop: %s", got)
	}
	if n := len(rec.ofKind(alert.KindProviderIgnoresStop)); n != 2 {
		t.Fatalf("alerts after the second overrun = %d, want 2", n)
	}
}

// What began before the provider was told is no overrun, however late it comes.
func TestK7MinutesFromBeforeTheStopAreNoOverrun(t *testing.T) {
	f := newUsageFixture(t)
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	now := f.br.Now().Unix()
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Reason: "no_funds", RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	for i := int64(0); i < 30; i++ {
		items, answer := k7Report(t, f.br, now-1800+60*i)
		if answer.Verdict != "stop" || countSKU(items, "sandbox.cpu") != 1 {
			t.Fatalf("minute %d of thirty that came at once: %+v, %d of cpu billed", i, answer, countSKU(items, "sandbox.cpu"))
		}
	}
	if n := len(rec.ofKind(alert.KindProviderIgnoresStop)); n != 0 {
		t.Fatalf("%d alerts about a provider that had not been told anything", n)
	}
}

func TestL1GTheWaitingAlertComesWhenThePassRanOutOfTime(t *testing.T) {
	oldCall := reportCallTimeout
	reportCallTimeout = time.Hour
	t.Cleanup(func() { reportCallTimeout = oldCall })
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	alerter := &l1Alerter{}
	_, br := l1Broker(t, []string{"acc-1"}, svc, alerter, clock)
	l1ReportMinute(t, br, now-2100, "acc-1")
	svc.hang["acc-1"] = true
	if err := l1PassUntilTheFirstCall(br, svc); err == nil {
		t.Fatal("the pass should end while the call hangs")
	}
	if got := len(alerter.ofKind(KindAccountChargesWaiting)); got != 1 {
		t.Fatalf("the account service hangs and nobody is told: %d alerts, want 1", got)
	}
}

func TestL2APartiallyRefusedMinuteKeepsItsAppliedItems(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	store, br, svc := l2Fixture(t, clock)
	partial := l2BilledBySKU(l1ReportMinute(t, br, now-120, "acc-1"))
	disk := partial["sandbox.disk"]
	var newer int64
	for _, it := range l1ReportMinute(t, br, now-60, "acc-1") {
		newer += it.AmountMicros
	}
	svc.reject[disk.EventID] = true
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	var charged int64
	var refusedRaw []byte
	if err := store.db.QueryRow(`SELECT charged, refused_items FROM usage_windows
		WHERE sandbox_id='sbx-acc-1' AND window_start=?`, now-120).Scan(&charged, &refusedRaw); err != nil {
		t.Fatal(err)
	}
	if charged != 1 {
		t.Fatalf("a minute with two applied items stayed uncharged: charged=%d", charged)
	}
	var refused []string
	if err := json.Unmarshal(refusedRaw, &refused); err != nil {
		t.Fatalf("refused_items is not a json list: %v", err)
	}
	if len(refused) != 1 || refused[0] != disk.EventID {
		t.Fatalf("refused_items = %v, want the disk event", refused)
	}
	var sentAt, neverResend int64
	if err := store.db.QueryRow(`SELECT sent_at, never_resend FROM account_outbox
		WHERE sandbox_id='sbx-acc-1' AND window_start=?`, now-120).Scan(&sentAt, &neverResend); err != nil {
		t.Fatal(err)
	}
	if sentAt == 0 || neverResend != 1 {
		t.Fatalf("outbox row sent_at=%d never_resend=%d, want sent and never re-sent", sentAt, neverResend)
	}
	lines := logs.FilterMessage("usage charged").All()
	if len(lines) != 1 {
		t.Fatalf("%d usage-charged lines, want 1", len(lines))
	}
	line := lines[0].ContextMap()
	wantMicros := newer
	for _, sku := range [2]string{"sandbox.cpu", "sandbox.mem"} {
		wantMicros += partial[sku].AmountMicros
	}
	if line["windows"] != int64(2) || line["micros"] != wantMicros {
		t.Fatalf("charged line windows=%v micros=%v, want 2 and %d (the refused item not counted)",
			line["windows"], line["micros"], wantMicros)
	}
	dayExpected := int64(0)
	for _, sku := range [2]string{"sandbox.cpu", "sandbox.mem"} {
		dayExpected += partial[sku].AmountMicros
	}
	now += 31 * 86400
	if err := br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	var minutes, accountMicros, providerMicros int64
	if err := store.db.QueryRow(`SELECT minutes, account_micros, provider_micros FROM usage_days
		WHERE account_id='acc-1'`).Scan(&minutes, &accountMicros, &providerMicros); err != nil {
		t.Fatal(err)
	}
	if minutes != 1 || accountMicros != dayExpected || providerMicros != dayExpected {
		t.Fatalf("the day holds minutes=%d account=%d provider=%d, want 1/%d/%d: only the applied items",
			minutes, accountMicros, providerMicros, dayExpected, dayExpected)
	}
}
