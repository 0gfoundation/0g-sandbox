package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func (f *knownOutage) postUsageFor(orderID, sandboxID string, windowStart int64) (int, map[string]any) {
	f.t.Helper()
	item := map[string]any{"sandbox_id": sandboxID, "order_id": orderID, "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
		"run_secs": 60, "present": true, "closed": false}
	body, _ := json.Marshal(map[string]any{"window_start": windowStart, "window_end": windowStart + 60, "items": []any{item}})
	headers, err := appauth.SignWithNonce(f.provKey, "prov-1", "broker-1", http.MethodPost, "/v1/usage", body, nil, f.clk.Now(), fmt.Sprintf("%032x", f.nonceSeqAfter()))
	if err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	var parsed map[string]any
	json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec.Code, parsed
}

func TestAKeyThatEndsIsKnownFromItsFirstOrder(t *testing.T) {
	f := newKnownOutage(t)
	ends := f.br.Now().Add(2 * time.Hour).Unix()
	f.accounts.keys[f.userAddr] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.userAddr,
		Products: []string{"sandbox"}, ExpiresAt: ends}
	code, raw := f.userCall(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"agentdna-base","name":"ends-soon"}`))
	if code != http.StatusOK {
		t.Fatalf("create with a key that ends in two hours: %d %s", code, raw)
	}
	var made map[string]any
	if err := json.Unmarshal(raw, &made); err != nil {
		t.Fatal(err)
	}
	sandboxID, _ := made["id"].(string)
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	orderID := ""
	for _, o := range orders {
		if o.SandboxID == sandboxID {
			orderID = o.ID
		}
	}
	if orderID == "" {
		t.Fatalf("no order for the sandbox %q", sandboxID)
	}
	f.accounts.failFor.Store(1)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(3 * time.Hour)})
	f.clk.Set(f.br.Now().Add(2*time.Hour + time.Minute))
	window := f.br.Now().Unix()/60*60 - 60
	status, answer := f.postUsageFor(orderID, sandboxID, window)
	if status != http.StatusOK {
		t.Fatalf("report at two hours and a minute: %d", status)
	}
	sandboxes, _ := answer["sandboxes"].(map[string]any)
	one, _ := sandboxes[sandboxID].(map[string]any)
	if one["verdict"] != "stop" || one["reason"] != "key_unusable" {
		t.Fatalf("the answer at two hours and a minute: %v, want stop key_unusable", one)
	}
}

func TestACreateRefusesAKeyThatANewerAnswerSaysMayNotBeUsed(t *testing.T) {
	f := newKnownOutage(t)
	f.accounts.lookupHook = func(addr string) (Key, error) {
		key := f.accounts.keys[addr]
		at := f.br.Now().Unix()
		if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: key.KeyID, Usable: false,
			BegunAt: at + 1, WrittenAt: at + 1, Cursor: 1}); err != nil {
			f.t.Fatal(err)
		}
		return key, nil
	}
	creates := f.prov.creates.Load()
	code, raw := f.userCall(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"agentdna-base","name":"newer-no"}`))
	if code != http.StatusForbidden || !strings.Contains(string(raw), "key_unusable") {
		t.Fatalf("a create whose key a newer answer refuses: %d %s", code, raw)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		if o.ID != "ord-1" {
			t.Fatalf("the refused create left the order %s", o.ID)
		}
	}
	if f.prov.creates.Load() != creates {
		t.Fatal("the refused create reached a provider")
	}
}

func TestAKeyWithoutAnOrderLeavesNoRow(t *testing.T) {
	f := newKnownOutage(t)
	if code, _ := f.userCall(t, http.MethodGet, "/api/sandbox", nil); code != http.StatusOK {
		t.Fatal("list")
	}
	if code, _ := f.userCall(t, http.MethodGet, "/v1/account", nil); code != http.StatusOK {
		t.Fatal("account")
	}
	var rows int
	if err := f.store.db.QueryRow(`SELECT count(*) FROM key_states`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("a list and the account view left %d rows in key_states", rows)
	}
}

func TestACreateThroughAGrantStoresTheKeyStateToo(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	g4GranteeCreate(t, f, appKey)
	_, ok, err := f.store.StoredKeyState(context.Background(), f.addr)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("a create through a grant left no row for the key")
	}
}
