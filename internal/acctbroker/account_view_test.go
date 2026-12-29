package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"crypto/ecdsa"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing/synctest"
)

func m1RunWith(t *testing.T, minutes, atOnce, itemsPerCall int, accounts []*m1Account) *m1Service {
	t.Helper()
	charges := 0
	for _, a := range accounts {
		charges += a.sandboxes * max(minutes-a.from, 0)
	}
	if raceDetector && charges > 2500 {
		t.Skipf("%d charges take minutes with the race detector; the smaller runs and the other tests of the outbox go through the same code", charges)
	}
	var svc *m1Service
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		if _, err := store.db.Exec(`PRAGMA synchronous=OFF; PRAGMA locking_mode=EXCLUSIVE; PRAGMA journal_mode=MEMORY`); err != nil {
			t.Fatal(err)
		}
		svc = m1NewService(accounts...)
		start := svc.start
		br := &Broker{Store: store, AppID: "broker-1", Accounts: svc, MaxItemAge: 3600, ReportItemsPerCall: itemsPerCall, ReportCallsAtOnce: atOnce,
			Now: time.Now, Alerter: &l1Alerter{}}
		for minute := 0; minute < minutes; minute++ {
			time.Sleep(time.Until(start.Add(time.Duration(minute+1) * time.Minute)))
			m1AddMinute(t, store, minute, start.Unix(), accounts)
			pass, cancel := context.WithTimeout(context.Background(), 50*time.Second)
			_ = br.DrainOutbox(pass, 1000)
			cancel()
		}
		rows, err := store.db.Query(`SELECT account_id, COUNT(*) FROM account_outbox WHERE sent_at=0 AND never_resend=0 GROUP BY account_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				t.Fatal(err)
			}
			svc.waiting[id] = n
		}
		for _, a := range accounts {
			for minute := a.from; minute < minutes; minute++ {
				ws := start.Unix() + int64(minute)*60
				if ws+60 >= time.Now().Unix()-3600 {
					break
				}
				for i := 0; i < a.sandboxes; i++ {
					for _, sku := range []string{"cpu", "mem", "disk"} {
						if !svc.known[eventID("prov-1", fmt.Sprintf("%s-%d", a.id, i), sku, ws)] {
							svc.lost[a.id]++
						}
					}
				}
			}
		}
	})
	if atOnce == 0 {
		atOnce = 4
	}
	if svc.mostOnce > atOnce {
		t.Errorf("%d calls at the same time, want at most %d", svc.mostOnce, atOnce)
	}
	if svc.twice {
		t.Error("two calls for one account at the same time")
	}
	return svc
}

func l1PassCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 2*time.Second)
}

func m1Always(takes time.Duration) func(int, int) (time.Duration, m1End) {
	return func(int, int) (time.Duration, m1End) { return takes, m1Answers }
}

func m1HangsFrom(from int, takes time.Duration) func(int, int) (time.Duration, m1End) {
	return func(minute, _ int) (time.Duration, m1End) {
		if minute >= from {
			return 0, m1Hangs
		}
		return takes, m1Answers
	}
}

func m1FailsIn(bad int, takes time.Duration) func(int, int) (time.Duration, m1End) {
	return func(minute, _ int) (time.Duration, m1End) {
		if minute == bad {
			return takes, m1Fails
		}
		return takes, m1Answers
	}
}

func m1Many(n int, prefix string, call func(int, int) (time.Duration, m1End)) []*m1Account {
	out := []*m1Account{}
	for i := 0; i < n; i++ {
		out = append(out, &m1Account{id: fmt.Sprintf("%s-%03d", prefix, i), sandboxes: 1, call: call})
	}
	return out
}

type ar4SecondKey struct {
	priv *ecdsa.PrivateKey
	addr string
}

var ar4SecondKeyCache *ecdsa.PrivateKey

func newSecondKey(t *testing.T, f *userFixture) *ar4SecondKey {
	t.Helper()
	if ar4SecondKeyCache == nil {
		k, _ := crypto.GenerateKey()
		ar4SecondKeyCache = k
	}
	priv := ar4SecondKeyCache
	addr := strings.ToLower(crypto.PubkeyToAddress(priv.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-second", KeyID: addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-second/"+addr] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	return &ar4SecondKey{priv: priv, addr: addr}
}

func l1PassUntilTheFirstCall(br *Broker, svc *l1Accounts) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for len(svc.calls()) == 0 && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		cancel()
	}()
	return br.DrainOutbox(ctx, 100)
}

type m4Panics struct{ *l1Accounts }

func (a *m4Panics) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	if items[0].AccountID == "acc-1" {
		panic("the client of acc-1 is broken")
	}
	return a.l1Accounts.ReportUsage(ctx, items)
}

type m6NoList struct{ Store }

func (s *m6NoList) PendingOutboxAccounts(context.Context, int64, int64) ([]AccountBacklog, error) {
	return nil, errors.New("database disk image is malformed")
}

func m13Broker(t *testing.T, store *SQLiteStore, svc *m1Service) *Broker {
	t.Helper()
	return &Broker{Store: store, AppID: "broker-1", Accounts: svc, MaxItemAge: 3600, ReportItemsPerCall: 200, Now: time.Now, Alerter: &l1Alerter{}}
}

func TestAR4EmptyAccountSeesNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	if parsed["account_id"] != "acc-1" || parsed["principal_id"] != "pr-1" || parsed["key_id"] != f.addr {
		t.Fatalf("identity = %v", parsed)
	}
	if parsed["serve"] != true || parsed["reason"] != "" {
		t.Fatalf("verdict = %v %v", parsed["serve"], parsed["reason"])
	}
	if parsed["left_micros"] != float64(1_000_000_000) {
		t.Fatalf("left = %v", parsed["left_micros"])
	}
	if parsed["open_orders"] != float64(0) || parsed["running_hourly_micros"] != float64(0) {
		t.Fatalf("orders = %v running = %v", parsed["open_orders"], parsed["running_hourly_micros"])
	}
	spend, _ := parsed["spent"].(map[string]any)
	if spend == nil || spend["today_micros"] != float64(0) || spend["month_micros"] != float64(0) {
		t.Fatalf("spent = %v", parsed["spent"])
	}
	sandboxes, _ := parsed["sandboxes"].([]any)
	if len(sandboxes) != 0 {
		t.Fatalf("sandboxes = %v", parsed["sandboxes"])
	}
	if _, ok := parsed["key_expires_at"]; !ok {
		t.Fatalf("no key_expires_at: %v", parsed)
	}
}

func (a *r5RecordingAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	if a.cut {
		<-ctx.Done()
		return Verdict{}, ctx.Err()
	}
	if ctx.Err() != nil {
		return Verdict{}, ctx.Err()
	}
	a.calls <- [3]string{accountID, principalID, keyID}
	return Verdict{Serve: true, PrincipalID: principalID, KeyID: keyID,
		Scopes: []Scope{{Kind: "account", ID: accountID}}}, nil
}

func (a *r5RecordingAccount) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (a *r7bVerdictAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	if a.failKeys[keyID] {
		return Verdict{}, errors.New("account down for this key")
	}
	return Verdict{Serve: true}, nil
}

func (a *r7bVerdictAccount) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	out := make([]VerdictAnswer, len(entries))
	for i, e := range entries {
		v, err := a.Verdict(ctx, e.AccountID, e.PrincipalID, e.KeyID)
		if err != nil {
			out[i].Err = err
			continue
		}
		out[i].Verdict = v
	}
	return out, nil
}

func (c *r4FeedClient) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	c.verdictCalls.Add(1)
	if c.failVerdict.Load() > 0 {
		return Verdict{}, errR4AccountDown()
	}
	return c.verdicts[accountID+"/"+principalID+"/"+keyID], nil
}

func (c *r4FeedClient) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, c.Verdict, entries)
}

func (c *r5FeedClient) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	c.verdictCalls.Add(1)
	return c.verdicts[accountID+"/"+principalID+"/"+keyID], nil
}

func (c *r5FeedClient) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, c.Verdict, entries)
}

func (a *l1Accounts) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	left := int64(1)
	return Verdict{Serve: true, PrincipalID: principalID, KeyID: keyID,
		Scopes: []Scope{{Kind: "account", ID: accountID, LeftMicros: &left}}}, nil
}

func (a *l1Accounts) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (s *m1Service) Verdict(context.Context, string, string, string) (Verdict, error) {
	return Verdict{Serve: true}, nil
}

func (s *m1Service) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, s.Verdict, entries)
}

func (h *r4HangingAccounts) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	h.calls.Add(1)
	<-make(chan struct{})
	return Verdict{}, nil
}

func (h *r4HangingAccounts) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, h.Verdict, entries)
}

func TestAR4VerdictNoNamesItsReason(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: false, Reason: "low_balance"}
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	if parsed["serve"] != false || parsed["reason"] != "low_balance" {
		t.Fatalf("verdict = %v %v", parsed["serve"], parsed["reason"])
	}
}

func TestAR4AnotherPrincipalsKeyOfTheSameAccount(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	second := newSecondKey(t, f)
	hdr := f.signUserReq(t, http.MethodGet, "/v1/account", nil, second.priv)
	code, body := f.call(t, http.MethodGet, "/v1/account", nil, hdr)
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	if code != http.StatusOK {
		t.Fatalf("second principal: code %d body %s", code, body)
	}
	if parsed["principal_id"] != "pr-second" || parsed["key_id"] != second.addr {
		t.Fatalf("identity = %v", parsed)
	}
}

func TestAR4UnusableKeyIsRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	key := f.accounts.keys[f.addr]
	key.Products = []string{"wallet"}
	f.accounts.keys[f.addr] = key
	code, parsed := ar4Get(t, f)
	if code != http.StatusForbidden || parsed["error"] != "key_not_usable" {
		t.Fatalf("unusable key: code %d body %v", code, parsed)
	}
}

func TestAR4AccountServiceDownIs503(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.accounts.failFor.Store(1)
	code, parsed := ar4Get(t, f)
	if code != http.StatusServiceUnavailable || parsed["error"] != "account_unavailable" {
		t.Fatalf("account down: code %d body %v", code, parsed)
	}
}

func TestAR4SpentTodayAndThisMonth(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	now := f.br.Now().UTC()
	today := now.Format("2006-01-02")
	firstOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	if _, err := f.store.db.Exec(`INSERT INTO account_spend (account_id,day,micros) VALUES
		('acc-1',?,3005),('acc-1',?,700),('acc-2',?,100)`,
		today, firstOfMonth+"05", firstOfMonth); err != nil {
		t.Fatal(err)
	}
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d", code)
	}
	spend, _ := parsed["spent"].(map[string]any)
	if spend["today_micros"] != float64(3005) {
		t.Fatalf("today = %v (want 3005)", spend["today_micros"])
	}
	if spend["month_micros"] != float64(3705) {
		t.Fatalf("month = %v (want 3705)", spend["month_micros"])
	}
}

func TestAR4SixQueriesAndFiftyMillisAtScale(t *testing.T) {
	f := newUserFixture(t)
	now := f.br.Now()
	for p := 0; p < 200; p++ {
		appID := fmt.Sprintf("q-%03d", p)
		l := &Listing{AppID: appID,
			URL:           "https://" + appID + ".example",
			Owner:         strings.ToLower(f.ownerAddr.Hex()),
			State:         ListingListed,
			Rate:          appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			BrokerAppID:   "broker-1",
			FirstListedAt: now.Unix() - 3600,
			CreatedAt:     now.Unix(),
			UpdatedAt:     now.Unix()}
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 100; i++ {
		o := ar4OpenOrder(fmt.Sprintf("ord-q-%03d", i), fmt.Sprintf("q-%03d", i), fmt.Sprintf("sbx-q-%03d", i))
		if err := f.store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	base := now.UTC()
	first := time.Date(base.Year(), base.Month(), 1, 0, 0, 0, 0, time.UTC)
	for d := 0; d < 90; d++ {
		day := first.AddDate(0, 0, d)
		if day.After(base) {
			break
		}
		if _, err := f.store.db.Exec(`INSERT INTO account_spend (account_id,day,micros) VALUES ('acc-1',?,100)`,
			day.Format("2006-01-02")); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = &ar4Gateway{}
	f.store.QueryCountReset()
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	if queries := f.store.QueryCount(); queries > 9 {
		t.Fatalf("queries = %d of a wallet's first request, budget 9: six, the one that keeps what its key was, the one that reads the sums and the one for what the wallet ordered before it was a key", queries)
	}
	f.store.QueryCountReset()
	if code, parsed := ar4Get(t, f); code != http.StatusOK {
		t.Fatalf("the second account view: code %d body %v", code, parsed)
	}
	if queries := f.store.QueryCount(); queries > 8 {
		t.Fatalf("queries = %d, budget 8 (with the ones for the sums and for what the wallet ordered before it was a key)", queries)
	}
	again := func() error {
		if code, body := ar4Get(t, f); code != http.StatusOK {
			return fmt.Errorf("account view: code %d body %v", code, body)
		}
		return nil
	}
	if took := fastestOf(t, 10, again); took > 50*time.Millisecond*busyMachine*raceSlowdown {
		t.Fatalf("the answer took %s (the providers answered at once)", took)
	}
	sandboxes, _ := parsed["sandboxes"].([]any)
	if len(sandboxes) != 100 {
		t.Fatalf("sandboxes = %d", len(sandboxes))
	}
	if spend, _ := parsed["spent"].(map[string]any); spend["month_micros"] == nil {
		t.Fatalf("no month spend: %v", parsed["spent"])
	}
}

func TestD9bImpossibleSizesAreLeftOutOfThePublicList(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	br := &Broker{Store: store,
		AppID: "broker-1",
		Now:   func() time.Time { return time.Unix(1800000000, 0) }}
	l := &Listing{AppID: "prov-1",
		URL:           "https://prov-1.example",
		Owner:         strings.ToLower("0x7777"),
		State:         ListingListed,
		Admission:     AdmissionAdmitted,
		Rate:          appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		BrokerAppID:   "broker-1",
		FirstListedAt: 1,
		CreatedAt:     1,
		UpdatedAt:     1}
	if err := store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	snaps := []SnapshotSize{
		{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10},
		{Name: "zero-cpu", State: "active", CPU: 0, MemGB: 4, DiskGB: 10},
		{Name: "negative-cpu", State: "active", CPU: -3, MemGB: 4, DiskGB: 10},
		{Name: "negative-price", State: "active", CPU: -2, MemGB: -4, DiskGB: -10},
		{Name: "huge-cpu", State: "active", CPU: 1 << 60, MemGB: 4, DiskGB: 10},
		{Name: "huge-disk", State: "active", CPU: 2, MemGB: 4, DiskGB: 1 << 60},
	}
	if _, err := store.ReplaceProviderSnapshots(context.Background(), "prov-1", snaps); err != nil {
		t.Fatal(err)
	}
	resp, err := br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Listings []struct {
			Snapshots []struct {
				Name         string `json:"name"`
				HourlyMicros int64  `json:"hourly_micros"`
			} `json:"snapshots"`
		} `json:"listings"`
	}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Listings) != 1 {
		t.Fatalf("public list has %d listings, want 1", len(parsed.Listings))
	}
	var names []string
	for _, sn := range parsed.Listings[0].Snapshots {
		names = append(names, sn.Name)
		if sn.HourlyMicros < 0 {
			t.Fatalf("snapshot %s is shown with a negative price", sn.Name)
		}
	}
	if len(names) != 1 || names[0] != "agentdna-base" {
		t.Fatalf("the public list shows snapshots routing would refuse: %v", names)
	}
}

func TestB11ARefusedKeyErrorNamesUnknownAndNotUsableOnEveryRoute(t *testing.T) {
	keyCases := []struct {
		name string
		mut  func(k Key) Key
		hook func(string) (Key, error)
		code string
	}{
		{"unknown key", nil, func(string) (Key, error) { return Key{}, ErrKeyUnknown }, "unknown_key"},
		{"suspended key", func(k Key) Key { k.Suspended = true; return k }, nil, "key_not_usable"},
		{"expired key", func(k Key) Key { k.ExpiresAt = 1799999999; return k }, nil, "key_not_usable"},
		{"key without the product", func(k Key) Key { k.Products = []string{"other"}; return k }, nil, "key_not_usable"},
	}
	for _, tc := range keyCases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
			if tc.mut != nil {
				f.accounts.keys[f.addr] = tc.mut(f.accounts.keys[f.addr])
			}
			if tc.hook != nil {
				f.accounts.lookupHook = tc.hook
			}
			for _, route := range b11BareRoutes(t) {
				code, hdr, body := b11Authed(t, f, route.method, route.path, nil)
				b11AssertError(t, code, hdr, body, http.StatusForbidden, tc.code)
			}
		})
	}
}

func TestD11OtherActionsByAnotherKeyMoveNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	order := d11Create(t, f)
	caller, _ := d11SecondKey(t, f, true)
	paths := []struct {
		method string
		path   string
	}{{
		method: http.MethodPost, path: "/api/sandbox/" + order.SandboxID + "/stop",
	}, {
		method: http.MethodPost, path: "/api/sandbox/" + order.SandboxID + "/archive",
	}, {
		method: http.MethodGet, path: "/api/sandbox/" + order.SandboxID,
	}}
	for _, tc := range paths {
		code, _ := caller.do(t, tc.method, tc.path, nil)
		if code < 200 || code >= 300 {
			t.Fatalf("%s %s: code %d", tc.method, tc.path, code)
		}
		fresh, err := f.store.GetOrder(context.Background(), order.ID)
		if err != nil {
			t.Fatal(err)
		}
		if fresh.PrincipalID != order.PrincipalID || fresh.KeyID != order.KeyID {
			t.Fatalf("%s moved the order: principal %s key %s", tc.method, fresh.PrincipalID, fresh.KeyID)
		}
	}
	code, _ := caller.do(t, http.MethodDelete, "/api/sandbox/"+order.SandboxID, nil)
	if code < 200 || code >= 300 {
		t.Fatalf("delete: code %d", code)
	}
	fresh, err := f.store.GetOrder(context.Background(), order.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.PrincipalID != order.PrincipalID || fresh.KeyID != order.KeyID {
		t.Fatalf("delete moved the order: principal %s key %s", fresh.PrincipalID, fresh.KeyID)
	}
}

func TestD1ARestoredKeyLiftsTheMarkOnAKeyEvent(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	order := d1SuspendThenMark(t, f)
	if err := f.br.handleAccountEvents(context.Background(), []AccountEvent{{Type: "key", KeyID: f.addr}}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start after a key event: %d %s", code, body)
	}
	if v := d1UsageVerdict(t, f, order, f.br.Now()); v != "continue" {
		t.Fatalf("report after a key event: %s", v)
	}
}

func TestD1ARestoredKeyLiftsTheMarkOnASuspensionEvent(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	order := d1SuspendThenMark(t, f)
	if err := f.br.handleAccountEvents(context.Background(), []AccountEvent{{Type: "suspension", AccountID: "acc-1"}}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start after a suspension event: %d %s", code, body)
	}
	if v := d1UsageVerdict(t, f, order, f.br.Now()); v != "continue" {
		t.Fatalf("report after a suspension event: %s", v)
	}
}

func TestD1AnOlderUsableReadFinishingLastCannotUnmarkTheKey(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	d11Create(t, f)
	cl := &clockBox{t: f.br.Now()}
	f.br.Now = cl.Now
	oldKey := f.accounts.keys[f.addr]
	var reads atomic.Int64
	releaseOld := make(chan struct{})
	f.accounts.lookupHook = func(addr string) (Key, error) {
		if reads.Add(1) == 1 {
			<-releaseOld
			k := oldKey
			k.Cursor = 4
			return k, nil
		}
		k := oldKey
		k.Suspended = true
		k.Cursor = 5
		return k, nil
	}
	oldDone := make(chan error, 1)
	go func() {
		oldDone <- f.br.handleAccountEvents(context.Background(), []AccountEvent{{Type: "key", KeyID: f.addr}})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for reads.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reads.Load() < 1 {
		t.Fatal("the older read never started")
	}
	cl.advance(time.Second)
	if err := f.br.handleAccountEvents(context.Background(), []AccountEvent{{Type: "key", KeyID: f.addr}}); err != nil {
		t.Fatal(err)
	}
	close(releaseOld)
	if err := <-oldDone; err != nil {
		t.Fatal(err)
	}
	unusable, err := f.store.KeyUnusable(context.Background(), f.addr, 1800000000)
	if err != nil {
		t.Fatal(err)
	}
	if !unusable {
		t.Fatal("an older read that finished last must not lift the mark of a newer unusable read")
	}
}

func TestD1RequestsStoreNothingForAKeyThatIsUsableOrUnknown(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil); code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	f.accounts.lookupHook = func(string) (Key, error) { return Key{}, ErrKeyUnknown }
	for i := 0; i < 3; i++ {
		stranger, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		hdr := f.signUserReq(t, http.MethodGet, "/api/sandbox", []byte{}, stranger)
		if code, _ := f.call(t, http.MethodGet, "/api/sandbox", []byte{}, hdr); code < 400 {
			t.Fatalf("a wallet the account service does not know must be refused, got %d", code)
		}
	}
	var rows int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM key_states`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("anyone can sign a request: it must not grow the database, got %d rows", rows)
	}
}

func TestK1AccountEventWithUnknownReasonChangesNothing(t *testing.T) {
	f := newK1Fixture(t)
	f.acct.push(AccountEvent{AccountID: "acc-1", Type: "account", Reason: "something_new"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-60, "key-1", "key-2"); a["sbx-key-1"].Verdict != "continue" || a["sbx-key-2"].Verdict != "continue" {
		t.Fatalf("an account event with an unknown reason changed the verdicts: %+v", a)
	}
}

func (a *l1Accounts) calls() [][]UsageItemReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([][]UsageItemReport, len(a.perCall))
	copy(out, a.perCall)
	return out
}
