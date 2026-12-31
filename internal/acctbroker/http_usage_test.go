package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

type acctJSON map[string]any

func httptestRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

type httpStubAccount struct{}

func (httpStubAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, nil
}
func (httpStubAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return Verdict{}, nil
}

func (a httpStubAccount) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}
func (httpStubAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}
func (httpStubAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}
func (httpStubAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

type httpUsageFixture struct {
	t        *testing.T
	store    *SQLiteStore
	br       *Broker
	provKey  *ecdsa.PrivateKey
	nonceSeq int
}

func newHTTPUsageFixture(t *testing.T) *httpUsageFixture {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	provKey, _ := crypto.GenerateKey()
	provSigner := crypto.PubkeyToAddress(provKey.PublicKey)
	resolver, err := appauth.NewStaticResolver("prov-1=" + provSigner.Hex())
	if err != nil {
		t.Fatal(err)
	}
	br := &Broker{Store: store,
		AppID:      "broker-1",
		Resolver:   resolver,
		MaxItemAge: 3600,
		Accounts:   &httpStubAccount{},
		Now:        time.Now}
	br.SetNonces(NewAppNonceStore(store), NewUserNonceStore(store))
	now := time.Now().Unix() / 60 * 60
	at := now - 7200
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1",
		URL:           "https://prov-1.example",
		Owner:         "0xowner",
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: at,
		CreatedAt:     at,
		UpdatedAt:     at,
		Rate:          appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct{ id, sbx string }{
		{"ord-1", "sbx-1"}, {"ord-2", "sbx-2"},
	} {
		o := openOrder(spec.id, "prov-1", spec.sbx, "acc-"+spec.sbx, "pr-1", "key-1")
		o.CreatedAt, o.UpdatedAt, o.OpenedAt = at, at, at
		if err := store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-sbx-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-sbx-2", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	return &httpUsageFixture{t: t, store: store, br: br, provKey: provKey}
}

func (f *httpUsageFixture) post(body map[string]any) (int, map[string]map[string]any) {
	f.t.Helper()
	f.nonceSeq++
	raw, _ := json.Marshal(body)
	headers, err := appauth.SignWithNonce(f.provKey, "prov-1", "broker-1", http.MethodPost, "/v1/usage", raw, nil, f.br.Now(), fmt.Sprintf("%032x", f.nonceSeq))
	if err != nil {
		f.t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptestRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	var parsed map[string]map[string]any
	json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec.Code, parsed
}

func alignedNow() int64 { return time.Now().Unix() / 60 * 60 }

func TestHTTPUsageBillsAndIdempotent(t *testing.T) {
	f := newHTTPUsageFixture(t)
	report := map[string]any{
		"window_start": alignedNow() - 60, "window_end": alignedNow(),
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-sbx-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	}
	code, resp := f.post(report)
	if code != http.StatusOK {
		t.Fatalf("code = %d %v", code, resp)
	}
	sbx := resp["sandboxes"]
	ans, _ := sbx["sbx-1"].(map[string]any)
	if ans["verdict"] != "continue" {
		t.Fatalf("answer = %v", ans)
	}

	pending, _ := f.store.PendingOutbox(context.Background(), 10)
	if len(pending) != 1 || len(pending[0].Items) != 3 {
		t.Fatalf("outbox = %+v", pending)
	}
	code2, resp2 := f.post(report)
	if code2 != http.StatusOK {
		t.Fatalf("repeat code = %d", code2)
	}
	sbx2 := resp2["sandboxes"]
	ans2, _ := sbx2["sbx-1"].(map[string]any)
	if ans2["verdict"] != "continue" {
		t.Fatalf("repeat answer = %v", ans2)
	}
	pending2, _ := f.store.PendingOutbox(context.Background(), 10)
	if len(pending2) != 1 {
		t.Fatalf("identical repeat billed again: %+v", pending2)
	}
}

func TestHTTPUsageRefusesChecks(t *testing.T) {
	f := newHTTPUsageFixture(t)
	item := func(sandbox, order, account string, cpu int64) map[string]any {
		return map[string]any{"sandbox_id": sandbox, "order_id": order, "account_id": account,
			"cpu": cpu, "mem_gb": 4, "disk_gb": 10, "run_secs": 30, "present": true, "closed": false}
	}
	cases := []map[string]any{
		{"window_start": alignedNow() - 55, "window_end": alignedNow() + 5, "items": []any{item("sbx-1", "ord-1", "acc-sbx-1", 2)}},
		{"window_start": alignedNow() - 60, "window_end": alignedNow() + 10, "items": []any{item("sbx-1", "ord-1", "acc-sbx-1", 2)}},
		{"window_start": alignedNow() - 6*3600 - 720, "window_end": alignedNow() - 6*3600 - 660, "items": []any{item("sbx-1", "ord-1", "acc-sbx-1", 2)}},
		{"window_start": alignedNow() - 60, "window_end": alignedNow(), "items": []any{item("sbx-1", "ord-1", "acc-sbx-1", 2), item("sbx-1", "ord-1", "acc-sbx-1", 2)}},
	}
	for i, body := range cases {
		code, _ := f.post(body)
		if code != http.StatusBadRequest {
			t.Fatalf("case %d: code %d, want 400", i, code)
		}
	}
	code, resp := f.post(map[string]any{
		"window_start": alignedNow() - 60, "window_end": alignedNow(),
		"items": []any{item("sbx-1", "ord-1", "acc-sbx-1", 4)},
	})
	if code != http.StatusOK {
		t.Fatalf("spec case code %d", code)
	}
	sbx := resp["sandboxes"]
	ans3, _ := sbx["sbx-1"].(map[string]any)
	if ans3["verdict"] != "stop" || ans3["reason"] != "spec_mismatch" {
		t.Fatalf("spec answer = %v", ans3)
	}
	pending, _ := f.store.PendingOutbox(context.Background(), 10)
	if len(pending) != 0 {
		t.Fatalf("spec mismatch billed: %+v", pending)
	}
}
