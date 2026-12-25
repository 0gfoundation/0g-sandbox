package acctbroker

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"crypto/ecdsa"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const resendSandboxes = 100

func seededItemSQL(prefix string, began int64) string {
	return fmt.Sprintf(`%d+n.i*60, '{}', '{}',
		'[{"event_id":"%s-'||o.sandbox_id||'-'||n.i||'","window_start":'||(%d+n.i*60)||',"window_end":'||(%d+n.i*60+60)||',"account_id":"acc-1","principal_id":"pr","key_id":"key","sku":"cpu","unit":"1000 cpu-seconds","quantity_micros":1000,"rate_micros":100,"amount_micros":100,"provider_micros":100,"provider_id":"prov-1","resource":"'||o.sandbox_id||'"}]'`,
		began, prefix, began, began)
}

const resendBatchExpect = 500

const oneItemJSON = `[{"event_id":"e-%s-%d","window_start":%d,"window_end":%d,"account_id":"acc-1","principal_id":"pr","key_id":"key","sku":"cpu","unit":"1000 cpu-seconds","quantity_micros":1000,"rate_micros":100,"amount_micros":100,"provider_micros":100,"provider_id":"prov-1","resource":"%s"}]`

type m3Accounts struct {
	stub     *stubAccount
	mu       sync.Mutex
	applied  map[string]bool
	refused  map[string]string
	start    map[string]int64
	balances map[string]int64
	calls    [][]UsageItemReport
	maxAge   int64
	now      func() int64
	failing  bool
}

func (a *m3Accounts) LookupKey(ctx context.Context, address string) (Key, error) {
	return a.stub.LookupKey(ctx, address)
}

func (a *m3Accounts) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return a.stub.Verdict(ctx, accountID, principalID, keyID)
}

func (a *m3Accounts) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func (a *m3Accounts) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return a.stub.Feed(ctx, cursor)
}

func (a *m3Accounts) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return a.stub.ReclaimCheck(ctx, accountID)
}

func (a *m3Accounts) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failing {
		return nil, nil, fmt.Errorf("m3: no answer")
	}
	a.calls = append(a.calls, items)
	outcomes := []ItemOutcome{}
	seen := map[UsageItemReport]bool{}
	for _, it := range items {
		seen[it] = true
		if reason, refused := a.refused[it.EventID]; refused {
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: reason})
			continue
		}
		if a.maxAge > 0 && it.WindowStart < a.now()-a.maxAge {
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: "too_old"})
			continue
		}
		if a.applied[it.EventID] {
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "duplicate", Reason: "seen"})
			continue
		}
		a.applied[it.EventID] = true
		a.balances[it.AccountID] -= it.AmountMicros
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	verdicts := []Verdict{}
	for it := range seen {
		verdicts = append(verdicts, Verdict{Serve: true, AccountID: it.AccountID, PrincipalID: it.PrincipalID, KeyID: it.KeyID})
	}
	return outcomes, verdicts, nil
}

func (a *m3Accounts) ForceRefusal(eventID, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refused[eventID] = reason
}

func (a *m3Accounts) Balance(accountID string) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.balances[accountID]
}

func (a *m3Accounts) ForgetEverything() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applied = map[string]bool{}
	balances := map[string]int64{}
	for acc, micros := range a.start {
		balances[acc] = micros
	}
	a.balances = balances
	a.calls = nil
}

func (a *m3Accounts) Calls() [][]UsageItemReport {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([][]UsageItemReport, len(a.calls))
	copy(out, a.calls)
	return out
}

type resendFixture struct {
	*userFixture
	client   *m3Accounts
	adminKey *ecdsa.PrivateKey
	nonces   atomic.Int64
}

func newResendFixture(t *testing.T) *resendFixture {
	t.Helper()
	f := newUserFixture(t)
	client := &m3Accounts{stub: f.accounts, applied: map[string]bool{}, refused: map[string]string{},
		start: map[string]int64{"acc-1": 100000000}, balances: map[string]int64{"acc-1": 100000000}}
	f.br.Accounts = client
	f.br.ProviderGateway = &silentGateway{}
	adminKey, _ := crypto.GenerateKey()
	f.br.AdminAddresses = append(f.br.AdminAddresses, crypto.PubkeyToAddress(adminKey.PublicKey))
	f.addListings()
	f.br.OwnerReader = &fakeRegistry{owners: map[string]common.Address{"broker-1": f.ownerAddr}}
	r := &resendFixture{userFixture: f, client: client, adminKey: adminKey}
	if err := f.store.CreateOrder(context.Background(),
		openOrder("ord-r3", "prov-1", "sbx-r3", "acc-1", "pr-1", f.addr)); err != nil {
		t.Fatal(err)
	}
	now := f.br.Now().Unix()
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr, Serve: true, RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *resendFixture) reportMinute(t *testing.T, ws int64) []AccountItem {
	t.Helper()
	body := map[string]any{
		"window_start": ws,
		"window_end":   ws + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-r3", "order_id": "ord-r3", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, _, items, err := r.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	return items
}

func (r *resendFixture) adminResend(t *testing.T, key *ecdsa.PrivateKey, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	path := "/v1/admin/usage/resend"
	msg := map[string]any{
		"action":      http.MethodPost + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  r.br.Now().Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("resend-%061d", r.nonces.Add(1)),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(r.br.SignerAddress.Hex()),
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	req, _ := http.NewRequest(http.MethodPost, "http://broker"+path, strings.NewReader(string(body)))
	req.Header.Set("X-Wallet-Address", strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()))
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(rawMsg))
	req.Header.Set("X-Wallet-Signature", hex.EncodeToString(sig))
	rec := httptest.NewRecorder()
	r.br.Handler().ServeHTTP(rec, req)
	return rec
}

func (r *resendFixture) minutesAnswer(t *testing.T, rec *httptest.ResponseRecorder) (int, map[string]any) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("resend answered %d: %s", rec.Code, rec.Body)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	return int(parsed["minutes"].(float64)), parsed
}

func (r *resendFixture) dayTotals(t *testing.T) map[string]int64 {
	t.Helper()
	rows, err := r.store.db.Query(`SELECT provider_app_id, account_id, COALESCE(SUM(minutes),0), COALESCE(SUM(account_micros),0) FROM usage_days GROUP BY provider_app_id, account_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var provider, account string
		var minutes, micros int64
		if err := rows.Scan(&provider, &account, &minutes, &micros); err != nil {
			t.Fatal(err)
		}
		out[provider+"/"+account+"/minutes"] = minutes
		out[provider+"/"+account+"/micros"] = micros
	}
	return out
}

func (r *resendFixture) spentOfMonth(t *testing.T) int64 {
	t.Helper()
	code, body := r.call(t, http.MethodGet, "/v1/account", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("account route answered %d: %s", code, body)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	spent := parsed["spent"].(map[string]any)
	return int64(spent["month_micros"].(float64))
}

func (r *resendFixture) outboxRow(t *testing.T, ws int64) (sentAt, neverResend int64) {
	t.Helper()
	if err := r.store.db.QueryRow(`SELECT sent_at, never_resend FROM account_outbox
		WHERE provider_app_id='prov-1' AND sandbox_id='sbx-r3' AND window_start=?`, ws).Scan(&sentAt, &neverResend); err != nil {
		t.Fatal(err)
	}
	return
}

func (r *resendFixture) resendMark(t *testing.T, ws int64) int64 {
	t.Helper()
	var resend int64
	if err := r.store.db.QueryRow(`SELECT COALESCE(resend,0) FROM account_outbox
		WHERE provider_app_id='prov-1' AND sandbox_id='sbx-r3' AND window_start=?`, ws).Scan(&resend); err != nil {
		t.Fatal(err)
	}
	return resend
}

func TestResendAfterTheServiceWasRestoredFromABackup(t *testing.T) {
	r := newResendFixture(t)
	now := r.br.Now().Unix()
	var charged int64
	var eventIDs []string
	minutes := []int64{now - 240, now - 180, now - 120}
	for _, ws := range minutes {
		for _, it := range r.reportMinute(t, ws) {
			charged += it.AmountMicros
			eventIDs = append(eventIDs, it.EventID)
		}
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	r.br.MaxItemAge = 3600
	r.br.UsageKeepDays = 1
	oldWS := now - 2*86400
	if _, err := r.store.db.Exec(`INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,charged,refused_items,taken_at)
		VALUES ('prov-1','sbx-old',?,'{}','{}',?,1,60,1,'[]',?+60)`, oldWS,
		fmt.Sprintf(oneItemJSON, "sbx-old", oldWS, oldWS, oldWS+60, "sbx-old"), oldWS); err != nil {
		t.Fatal(err)
	}
	if err := r.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	days, spent := r.dayTotals(t), r.spentOfMonth(t)
	balanceAfterCharge := r.client.Balance("acc-1")
	r.client.ForgetEverything()

	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored from a backup"}`, minutes[0])))
	n, _ := r.minutesAnswer(t, rec)
	if n != 3 {
		t.Fatalf("minutes made to wait again: %d, want 3", n)
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	calls := r.client.Calls()
	if len(calls) != 1 {
		t.Fatalf("the minutes were sent in %d calls, want 1", len(calls))
	}
	sent := map[string]bool{}
	for _, it := range calls[0] {
		sent[it.EventID] = true
	}
	for _, id := range eventIDs {
		if !sent[id] {
			t.Fatalf("the event id %s did not arrive again", id)
		}
	}
	if len(sent) != len(eventIDs) {
		t.Fatalf("%d event ids arrived, want %d", len(sent), len(eventIDs))
	}
	if got := r.client.Balance("acc-1"); got != balanceAfterCharge {
		t.Fatalf("the balance over there is %d, want %d", got, balanceAfterCharge)
	}
	if got := r.spentOfMonth(t); got != spent {
		t.Fatalf("the month's spend changed by the resend: %d, want %d", got, spent)
	}
	got := r.dayTotals(t)
	if got["prov-1/acc-1/minutes"] != days["prov-1/acc-1/minutes"] || got["prov-1/acc-1/micros"] != days["prov-1/acc-1/micros"] {
		t.Fatalf("the day totals changed by the resend: %v want %v", got, days)
	}
	if _, err := r.store.db.Exec(`DELETE FROM usage_days`); err != nil {
		t.Fatal(err)
	}
}

func TestResendBringsAMinuteBackWithoutItsRefusedItem(t *testing.T) {
	r := newResendFixture(t)
	now := r.br.Now().Unix()
	refusedWS := now - 180
	refusedItems := r.reportMinute(t, refusedWS)
	plainItems := r.reportMinute(t, now-120)
	var refusedID string
	var kept int64
	for _, it := range refusedItems {
		if it.SKU == "disk" {
			refusedID = it.EventID
			continue
		}
		kept += it.AmountMicros
	}
	if refusedID == "" {
		t.Fatal("no disk item to refuse")
	}
	r.client.ForceRefusal(refusedID, "bad_item")
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, neverResend := r.outboxRow(t, refusedWS); neverResend != 1 {
		t.Fatal("the refused item was not kept")
	}
	if _, err := r.store.db.Exec(`DELETE FROM account_outbox WHERE provider_app_id='prov-1' AND sandbox_id='sbx-r3' AND window_start=?`, refusedWS); err != nil {
		t.Fatal(err)
	}
	days, spent := r.dayTotals(t), r.spentOfMonth(t)
	balanceAfterCharge := r.client.Balance("acc-1")
	r.client.ForgetEverything()

	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored from a backup"}`, refusedWS)))
	n, _ := r.minutesAnswer(t, rec)
	if n != 2 {
		t.Fatalf("minutes made to wait again: %d, want 2", n)
	}
	var itemsJSON []byte
	if err := r.store.db.QueryRow(`SELECT items_json FROM account_outbox WHERE provider_app_id='prov-1' AND sandbox_id='sbx-r3' AND window_start=?`, refusedWS).Scan(&itemsJSON); err != nil {
		t.Fatal(err)
	}
	var back []AccountItem
	if err := json.Unmarshal(itemsJSON, &back); err != nil {
		t.Fatal(err)
	}
	if len(back) != 2 {
		t.Fatalf("the minute came back with %d items, want the two that were taken", len(back))
	}
	for _, it := range back {
		if it.EventID == refusedID {
			t.Fatal("the refused item came back with the minute")
		}
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := r.client.Balance("acc-1"); got != balanceAfterCharge {
		t.Fatalf("the balance over there is %d, want %d", got, balanceAfterCharge)
	}
	if got := r.dayTotals(t); got["prov-1/acc-1/micros"] != days["prov-1/acc-1/micros"] {
		t.Fatalf("the day totals changed by the resend: %v want %v", got, days)
	}
	if got := r.spentOfMonth(t); got != spent {
		t.Fatalf("the month's spend changed by the resend: %d, want %d", got, spent)
	}
	if sentAt, neverResend := r.outboxRow(t, refusedWS); sentAt == 0 || neverResend != 0 {
		t.Fatalf("the minute again: sent_at=%d never_resend=%d", sentAt, neverResend)
	}
	if mark := r.resendMark(t, refusedWS); mark != 1 {
		t.Fatalf("the minute again carries no resend mark: %d", mark)
	}
	_ = plainItems
}

func TestResendToAServiceThatForgotNothingChangesNothing(t *testing.T) {
	r := newResendFixture(t)
	now := r.br.Now().Unix()
	ws := now - 120
	for _, it := range r.reportMinute(t, ws) {
		_ = it
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	days, spent := r.dayTotals(t), r.spentOfMonth(t)
	balanceAfterCharge := r.client.Balance("acc-1")

	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"nothing was lost"}`, ws)))
	n, _ := r.minutesAnswer(t, rec)
	if n != 1 {
		t.Fatalf("minutes made to wait again: %d, want 1", n)
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := r.client.Balance("acc-1"); got != balanceAfterCharge {
		t.Fatalf("a duplicate answer changed the balance: %d, want %d", got, balanceAfterCharge)
	}
	if got := r.dayTotals(t); got["prov-1/acc-1/micros"] != days["prov-1/acc-1/micros"] {
		t.Fatal("a duplicate answer changed the day totals")
	}
	if got := r.spentOfMonth(t); got != spent {
		t.Fatal("a duplicate answer changed the month's spend")
	}
	if sentAt, neverResend := r.outboxRow(t, ws); sentAt == 0 || neverResend != 0 {
		t.Fatalf("after a duplicate answer: sent_at=%d never_resend=%d", sentAt, neverResend)
	}
	var refusedRaw []byte
	if err := r.store.db.QueryRow(`SELECT refused_items FROM usage_windows WHERE provider_app_id='prov-1' AND sandbox_id='sbx-r3' AND window_start=?`, ws).Scan(&refusedRaw); err != nil {
		t.Fatal(err)
	}
	if string(refusedRaw) != "[]" {
		t.Fatalf("a duplicate answer wrote refused_items: %s", refusedRaw)
	}
}

func TestAResendAnsweredTooOldChangesNothing(t *testing.T) {
	r := newResendFixture(t)
	now := r.br.Now().Unix()
	ws := now - 120
	r.reportMinute(t, ws)
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	days, spent := r.dayTotals(t), r.spentOfMonth(t)
	r.client.maxAge = 60
	r.client.now = func() int64 { return r.br.Now().Unix() }
	r.client.ForgetEverything()

	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored from a backup"}`, ws)))
	n, _ := r.minutesAnswer(t, rec)
	if n != 1 {
		t.Fatalf("minutes made to wait again: %d, want 1", n)
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, neverResend := r.outboxRow(t, ws); neverResend != 1 {
		t.Fatal("a minute answered too_old must not go out again")
	}
	if got := r.dayTotals(t); got["prov-1/acc-1/micros"] != days["prov-1/acc-1/micros"] {
		t.Fatal("a too_old answer changed the day totals")
	}
	if got := r.spentOfMonth(t); got != spent {
		t.Fatal("a too_old answer changed the month's spend")
	}
	var charged int64
	var refusedRaw []byte
	if err := r.store.db.QueryRow(`SELECT charged, refused_items FROM usage_windows WHERE provider_app_id='prov-1' AND sandbox_id='sbx-r3' AND window_start=?`, ws).Scan(&charged, &refusedRaw); err != nil {
		t.Fatal(err)
	}
	if charged != 1 || string(refusedRaw) != "[]" {
		t.Fatalf("charged=%d refused=%s: a too_old answer must change no total", charged, refusedRaw)
	}
}

func TestTheResendRouteRefusesWhatItMust(t *testing.T) {
	r := newResendFixture(t)
	now := r.br.Now().Unix()
	stranger, _ := crypto.GenerateKey()
	body := func(since int64, reason string) []byte {
		raw, _ := json.Marshal(map[string]any{"since": since, "reason": reason})
		return raw
	}
	rec := r.adminResend(t, stranger, body(now-60, "why"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("a stranger's resend: %d %s", rec.Code, rec.Body)
	}
	for name, sub := range map[string]struct {
		body []byte
	}{
		"since in the future": {body(now+60, "why")},
		"since too long ago":  {body(now-2*86400, "why")},
		"no reason":           {body(now-60, "")},
	} {
		r.br.MaxItemAge = 86400
		rec := r.adminResend(t, r.adminKey, sub.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		var parsed map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
			t.Fatal(err)
		}
		if name == "no reason" {
			if parsed["error"] != "bad_request" || parsed["field"] != "reason" {
				t.Fatalf("%s answered %v", name, parsed)
			}
			continue
		}
		if parsed["error"] != "bad_request" || parsed["field"] != "since" {
			t.Fatalf("%s answered %v", name, parsed)
		}
	}
	r.br.MaxItemAge = 0
	rec = r.adminResend(t, r.adminKey, body(now-60, "why"))
	if rec.Code != http.StatusOK {
		t.Fatalf("a resend within every bound: %d %s", rec.Code, rec.Body)
	}
}

func TestAResendCutOffHasDoneItsPartAndIsHarmlessAgain(t *testing.T) {
	r := newResendFixture(t)
	core, logs := observer.New(zapcore.InfoLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	now := r.br.Now().Unix()
	const seeded = 500
	ws := now - 60*int64(seeded+2)
	tx, err := r.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < seeded; i++ {
		sandbox := fmt.Sprintf("sbx-seed-%03d", i)
		rowWS := ws + 60*int64(i)
		if _, err := tx.Exec(`INSERT INTO usage_windows
			(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,charged,refused_items,taken_at)
			VALUES ('prov-1',?,?,'{}','{}',?,1,60,1,'[]',?+60)`,
			sandbox, rowWS, fmt.Sprintf(oneItemJSON, sandbox, rowWS, rowWS, rowWS+60, sandbox), rowWS); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at,sent_at)
			VALUES ('prov-1',?,?,'acc-1',?,?,?)`,
			sandbox, rowWS, fmt.Sprintf(oneItemJSON, sandbox, rowWS, rowWS, rowWS+60, sandbox), rowWS, rowWS+1); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	r.reportMinute(t, now-120)
	r.reportMinute(t, now-60)
	if err := r.br.DrainOutbox(context.Background(), 2000); err != nil {
		t.Fatal(err)
	}
	stops := 0
	r.store.cleanHook = func() error {
		stops++
		if stops == 2 {
			return errK1Killed
		}
		return nil
	}
	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"cut off"}`, ws-60)))
	r.store.cleanHook = nil
	var cut struct {
		Error   string
		Minutes int
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cut); err != nil || rec.Code != http.StatusInternalServerError || cut.Error != "internal_error" || cut.Minutes != resendBatchExpect {
		t.Fatalf("a cut off resend answered %d %s, want an error that names the %d minutes of its first batch", rec.Code, rec.Body, resendBatchExpect)
	}
	lines := logs.FilterMessage("usage sent again").All()
	if len(lines) != 1 {
		t.Fatalf("%d resend log lines, want 1", len(lines))
	}
	details := lines[0].ContextMap()
	if details["admin"] == nil || details["reason"] != "cut off" || details["since"] != ws-60 || details["minutes"] != int64(resendBatchExpect) {
		t.Fatalf("the resend log line: %v", details)
	}
	rec = r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"asked again"}`, ws-60)))
	n, _ := r.minutesAnswer(t, rec)
	if n != seeded+2-resendBatchExpect {
		t.Fatalf("asking again did %d more minutes, want %d", n, seeded+2-resendBatchExpect)
	}
	pending, err := r.store.PendingOutbox(context.Background(), 2000)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != seeded+2 {
		t.Fatalf("%d minutes wait, want %d", len(pending), seeded+2)
	}
}

func TestADatabaseFromBeforeTheResendColumn(t *testing.T) {
	r := newResendFixture(t)
	now := r.br.Now().Unix()
	ws := now - 120
	r.reportMinute(t, ws)
	if err := r.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.db.Exec(`DROP INDEX IF EXISTS account_outbox_wait_sums`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.db.Exec(`ALTER TABLE account_outbox DROP COLUMN resend`); err != nil {
		t.Fatal(err)
	}
	if err := r.store.Migrate(); err != nil {
		t.Fatalf("a database from before the column does not migrate: %v", err)
	}
	rec := r.adminResend(t, r.adminKey, []byte(fmt.Sprintf(`{"since":%d,"reason":"restored from a backup"}`, ws)))
	n, _ := r.minutesAnswer(t, rec)
	if n != 1 {
		t.Fatalf("minutes made to wait again: %d, want 1", n)
	}
}

type resendStore struct {
	*SQLiteStore
	dir string
}

func newResendScaleStore(t *testing.T, oldMinutes, youngMinutes int) *resendStore {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	t.Cleanup(func() { db.Close() })
	s := &SQLiteStore{db: db}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, fill := range []struct {
		stmt string
		n    int
	}{
		{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
			INSERT INTO orders (id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at)
			SELECT 'o-'||i, 'prov-1', 'sbx-'||i, 'acc-1', 'pr', 'key', 2, 4, 10, 100, 100, 100, 'open', 1, 1 FROM n`, resendSandboxes},
		{`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
			INSERT INTO usage_windows (provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,charged,refused_items,taken_at)
			SELECT o.provider_app_id, o.sandbox_id, ` + seededItemSQL("e", 1700000000) + `, 1, 60, 1, '[]', 1700000000+n.i*60+60 FROM n, orders o`, oldMinutes / resendSandboxes},
	} {
		if fill.n > 0 {
			if _, err := tx.Exec(fill.stmt, fill.n); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := tx.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO usage_windows (provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,charged,refused_items,taken_at)
		SELECT o.provider_app_id, o.sandbox_id, `+seededItemSQL("y", 1750000000)+`, 1, 60, 1, '[]', 1750000000+n.i*60+60 FROM n, orders o`, youngMinutes/resendSandboxes); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at,sent_at)
		SELECT provider_app_id, sandbox_id, window_start, 'acc-1', account_items, window_start, window_start+1
		FROM usage_windows WHERE window_start >= 1750000000`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return &resendStore{SQLiteStore: s}
}

func (s *resendStore) broker(t *testing.T) (*Broker, *ecdsa.PrivateKey) {
	t.Helper()
	adminKey, _ := crypto.GenerateKey()
	br := &Broker{Store: s.SQLiteStore, AppID: "broker-1",
		SignerAddress:  crypto.PubkeyToAddress(adminKey.PublicKey),
		AdminAddresses: []common.Address{crypto.PubkeyToAddress(adminKey.PublicKey)},
		Accounts:       newM2Accounts(1 << 40),
		userNonces:     newTestNonceStore(),
		Now:            func() time.Time { return time.Unix(1760000000, 0) },
		orderIDs:       func() string { return "ord" }}
	return br, adminKey
}

func (s *resendStore) postResend(t *testing.T, br *Broker, key *ecdsa.PrivateKey, since int64) (int, time.Duration, error) {
	t.Helper()
	body := []byte(fmt.Sprintf(`{"since":%d,"reason":"growth"}`, since))
	msg := map[string]any{
		"action":      "POST:/v1/admin/usage/resend",
		"body_sha256": appauth.BodySum(body),
		"expires_at":  br.Now().Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("resend-%061d", noncesForResend.Add(1)),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(br.SignerAddress.Hex()),
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	req, _ := http.NewRequest(http.MethodPost, "http://broker/v1/admin/usage/resend", strings.NewReader(string(body)))
	req.Header.Set("X-Wallet-Address", strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()))
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(rawMsg))
	req.Header.Set("X-Wallet-Signature", hex.EncodeToString(sig))
	rec := httptest.NewRecorder()
	began := time.Now()
	br.Handler().ServeHTTP(rec, req)
	took := time.Since(began)
	if rec.Code != http.StatusOK {
		t.Fatalf("resend answered %d: %s", rec.Code, rec.Body)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	return int(parsed["minutes"].(float64)), took, nil
}

var noncesForResend atomic.Int64

func TestAResendCostsWhatItMatchesNotWhatItKeeps(t *testing.T) {
	const young = 10000
	youngStore := newResendScaleStore(t, 0, young)
	oldStore := newResendScaleStore(t, 1000000, young)
	youngBR, youngKey := youngStore.broker(t)
	oldBR, oldKey := oldStore.broker(t)
	since := int64(1750000000)
	n, _, err := youngStore.postResend(t, youngBR, youngKey, since)
	if err != nil || n != young {
		t.Fatalf("young resend: %d minutes, err %v", n, err)
	}
	n, _, err = oldStore.postResend(t, oldBR, oldKey, since)
	if err != nil || n != young {
		t.Fatalf("old resend: %d minutes, err %v", n, err)
	}
	undo := func(s *resendStore) {
		if _, err := s.db.Exec(`UPDATE account_outbox SET sent_at=window_start+1 WHERE window_start >= ?`, since); err != nil {
			t.Fatal(err)
		}
	}
	short := fastestOf(t, 10, func() error {
		undo(youngStore)
		_, _, err := youngStore.postResend(t, youngBR, youngKey, since)
		return err
	})
	long := fastestOf(t, 10, func() error {
		undo(oldStore)
		_, _, err := oldStore.postResend(t, oldBR, oldKey, since)
		return err
	})
	t.Logf("resend of %d minutes: %s young, %s with a million minutes of history", young, short.Round(time.Microsecond), long.Round(time.Microsecond))
	if long > 10*short+500*time.Microsecond {
		t.Fatalf("a resend with a million minutes of history costs %s, want no more than %s", long, 10*short)
	}
}

func TestAResendBatchHoldsTheDatabaseBriefly(t *testing.T) {
	const rows = 500
	s := newResendScaleStore(t, 0, rows)
	br, key := s.broker(t)
	undo := func() {
		if _, err := s.db.Exec(`UPDATE account_outbox SET sent_at=window_start+1 WHERE window_start >= 1750000000`); err != nil {
			t.Fatal(err)
		}
	}
	best := time.Hour
	for i := 0; i < 10; i++ {
		undo()
		began := time.Now()
		if _, _, err := s.postResend(t, br, key, 1750000000); err != nil {
			t.Fatal(err)
		}
		best = min(best, time.Since(began))
	}
	if best > 200*time.Millisecond {
		t.Fatalf("the longest transaction of a resend batch: %s, want at most 200ms", best)
	}
}

func TestAResentMinuteDoesNotCountForTheWaitingAlert(t *testing.T) {
	r := newResendFixture(t)
	rec := &recordingAlerter{}
	r.br.SetAlerter(rec)
	r.br.MaxItemAge = 7200
	now := r.br.Now().Unix()
	ws := now - 7100
	items := fmt.Sprintf(oneItemJSON, "sbx-a", ws, ws, ws+60, "sbx-a")
	if _, err := r.store.db.Exec(`INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,charged,refused_items,taken_at)
		VALUES ('prov-1','sbx-a',?,'{}','{}',?,1,60,1,'[]',?+60)`, ws, items, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.db.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at,sent_at)
		VALUES ('prov-1','sbx-a',?,'acc-1',?,?,?)`, ws, items, ws, ws+1); err != nil {
		t.Fatal(err)
	}
	plainItems := fmt.Sprintf(oneItemJSON, "sbx-b", ws, ws, ws+60, "sbx-b")
	if _, err := r.store.db.Exec(`INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,charged,refused_items,taken_at)
		VALUES ('prov-1','sbx-b',?,'{}','{}',?,1,60,0,'[]',0)`, ws, plainItems); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.db.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at)
		VALUES ('prov-1','sbx-b',?,'acc-1',?,?)`, ws, plainItems, ws); err != nil {
		t.Fatal(err)
	}
	r.client.failing = true
	if err := r.br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("a drain with a failing service must fail")
	}
	first := rec.ofKind(KindAccountChargesWaiting)
	if len(first) != 1 {
		t.Fatalf("the waiting minute of an ordinary report raised %d alerts, want 1", len(first))
	}
	r.br.Now = func() time.Time { return time.Unix(now+10800, 0) }
	if _, err := r.store.ResendUsage(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	if err := r.br.DrainOutbox(context.Background(), 100); err == nil {
		t.Fatal("a drain with a failing service must fail")
	}
	again := rec.ofKind(KindAccountChargesWaiting)[1:]
	if len(again) != 1 {
		t.Fatalf("after the resend there were %d new alerts, want 1", len(again))
	}
	if minutes, _ := again[0].details["minutes"].(int64); minutes != 1 {
		t.Fatalf("the waiting alert counted %v minutes, want the 1 that was never sent again", again[0].details["minutes"])
	}
}

func TestOldMinutesAreKeptAsLongAsTheServiceTakesThem(t *testing.T) {
	r := newResendFixture(t)
	r.br.MaxItemAge = 3 * 86400
	r.br.UsageKeepDays = 1
	now := r.br.Now().Unix()
	ws := now - 2*86400
	items := fmt.Sprintf(oneItemJSON, "sbx-old", ws, ws, ws+60, "sbx-old")
	if _, err := r.store.db.Exec(`INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs,charged,refused_items,taken_at)
		VALUES ('prov-1','sbx-old',?,'{}','{}',?,1,60,1,'[]',?+60)`, ws, items, ws); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.db.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at,sent_at)
		VALUES ('prov-1','sbx-old',?,'acc-1',?,?,?)`, ws, items, ws, ws+1); err != nil {
		t.Fatal(err)
	}
	if err := r.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	var left int64
	if err := r.store.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE window_start=?`, ws).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 1 {
		t.Fatalf("a minute the account service still takes was kept for %d days only", r.br.UsageKeepDays)
	}
	n, err := r.store.ResendUsage(context.Background(), ws)
	if err != nil || n != 1 {
		t.Fatalf("the kept minute can be sent again: n=%d err=%v", n, err)
	}
}
