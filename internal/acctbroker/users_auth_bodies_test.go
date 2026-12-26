package acctbroker

import (
	"context"
	"strings"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"net/http"
	"net/http/httptest"
)

func TestK8ParsedSandboxBodyReturnsOnlyDocumentedFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"sbx-x","state":"started","cpu":2,"memory":4,"disk":10,"labels":{"team":"a"},"snapshot":{"id":"s"},"timestamps":{"created":"t"},"preview_urls":{"app":"https://u"},"probe_secret_field":"leak"}`))
	}))
	defer srv.Close()
	f := newUserFixture(t)
	f.addListings()
	k8Listing(t, f, "prov-k8", srv.URL, appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100})
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "prov-k8",
		[]SnapshotSize{{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	body := createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-k8" })
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", body, nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, resp)
	}
	var got map[string]any
	if err := json.Unmarshal(resp, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["probe_secret_field"]; ok {
		t.Fatalf("an undocumented provider field leaked to the user: %s", resp)
	}
	for _, want := range []string{"id", "state", "cpu", "labels", "preview_urls"} {
		if _, ok := got[want]; !ok {
			t.Fatalf("documented field %s missing from the create response: %s", want, resp)
		}
	}
}

func TestAnOrderThatIsClosedIsGoneForItsUser(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-x", "prov-1", "sbx-x", "acc-1", "pr-1", f.addr)); err != nil {
		t.Fatal(err)
	}
	gw := &l3Gateway{}
	f.br.ProviderGateway = gw
	if code, body := f.call(t, http.MethodGet, "/api/sandbox/sbx-x", nil, nil); code != http.StatusOK {
		t.Fatalf("an open order answered %d %s", code, body)
	}
	if _, err := f.store.db.Exec(`UPDATE orders SET state='closed' WHERE id='ord-x'`); err != nil {
		t.Fatal(err)
	}
	gw.calls = nil
	for _, r := range []struct{ method, path string }{
		{http.MethodGet, "/api/sandbox/sbx-x"},
		{http.MethodPost, "/api/sandbox/sbx-x/start"},
		{http.MethodPost, "/api/sandbox/sbx-x/stop"},
		{http.MethodPost, "/api/sandbox/sbx-x/archive"},
		{http.MethodDelete, "/api/sandbox/sbx-x"},
	} {
		if code, body := f.call(t, r.method, r.path, nil, nil); code != http.StatusNotFound {
			t.Errorf("%s %s of a closed order answered %d %s, want 404", r.method, r.path, code, body)
		}
	}
	if len(gw.calls) != 0 {
		t.Fatalf("a closed order reached the provider: %+v", gw.calls)
	}
}

func TestR7SandboxBodyWithDaytonaShapesIsParsed(t *testing.T) {
	out, _, ok := parsedJSONBody(200, []byte(r7DaytonaSandbox))
	if !ok {
		t.Fatalf("a Daytona sandbox object was refused")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != "sbx-1" || got["snapshot"] != "agentdna-base" || got["name"] != "agent-7" || got["state"] != "started" {
		t.Fatalf("fields lost: %s", out)
	}
	labels, _ := got["labels"].(map[string]any)
	if labels["0g-sealed"] != "true" {
		t.Fatalf("labels lost: %s", out)
	}
}

func TestR7SandboxBodyDropsAWronglyTypedFieldOnly(t *testing.T) {
	body := `{"id":"sbx-1","state":"started","cpu":2,"memory":4,"disk":10,"snapshot":{"id":"s"},"labels":"oops","unknown_field":"leak"}`
	out, _, ok := parsedJSONBody(200, []byte(body))
	if !ok {
		t.Fatalf("one wrongly typed field refused the whole body")
	}
	var got map[string]any
	json.Unmarshal(out, &got)
	if got["id"] != "sbx-1" || got["state"] != "started" {
		t.Fatalf("well-typed fields lost: %s", out)
	}
	for _, f := range []string{"snapshot", "labels", "unknown_field"} {
		if _, has := got[f]; has {
			t.Fatalf("%s should have been dropped: %s", f, out)
		}
	}
}

func TestL3UserAuthTableThroughTheHandler(t *testing.T) {
	cases := []struct {
		name        string
		wantPass    bool
		mutate      func(map[string]any)
		rewriteBody func([]byte) []byte
	}{
		{name: "a signed create passes", wantPass: true},
		{name: "a message without its body's hash",
			mutate: func(m map[string]any) { delete(m, "body_sha256") }},
		{name: "a signature for one path works on another",
			mutate: func(m map[string]any) { m["action"] = "GET:/api/sandbox" }},
		{name: "a message signed for a provider works at the broker",
			mutate: func(m map[string]any) { m["provider"] = "prov-1" }},
		{name: "an expired message",
			mutate: func(m map[string]any) { m["expires_at"] = time.Unix(1800000000, 0).Unix() - 1 }},
		{name: "a message that is valid for days",
			mutate: func(m map[string]any) { m["expires_at"] = time.Unix(1800000000, 0).Add(24 * time.Hour).Unix() }},
		{name: "the body can be changed after signing",
			rewriteBody: func(in []byte) []byte {
				rewritten := map[string]any{"snapshot": "agentdna-base", "name": "agent-2"}
				raw, _ := json.Marshal(rewritten)
				return raw
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
			signed := createBody(f, nil)
			sent := signed
			if tc.rewriteBody != nil {
				sent = tc.rewriteBody(signed)
			}
			hdr := l3SignedHeaders(t, f, http.MethodPost, "/api/sandbox", signed, tc.mutate)
			code, body := f.call(t, http.MethodPost, "/api/sandbox", sent, hdr)
			if tc.wantPass {
				if code != http.StatusOK {
					t.Fatalf("the signed create was refused: %d %s", code, body)
				}
				if got := f.prov1.creates.Load(); got != 1 {
					t.Fatalf("the good create reached the provider %d times, want 1", got)
				}
				return
			}
			if code != http.StatusUnauthorized {
				t.Fatalf("a tampered create passed: %d %s", code, body)
			}
			if got := f.prov1.creates.Load() + f.prov2.creates.Load(); got != 0 {
				t.Fatalf("a tampered create reached a provider %d times", got)
			}
			var m map[string]any
			if err := json.Unmarshal(body, &m); err != nil || m["error"] != "unauthorized" {
				t.Fatalf("body = %s, want unauthorized", body)
			}
			orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
			if err != nil {
				t.Fatal(err)
			}
			if len(orders) != 0 {
				t.Fatalf("a refused create placed %d orders", len(orders))
			}
		})
	}
}

func TestR7bOtherUserBodyLimitIs64KiB(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatal("no sandbox to start")
	}
	orders, _ := f.store.ListOrdersByAccount(t.Context(), "acc-1")
	path := "/api/sandbox/" + orders[0].SandboxID + "/start"
	atLimit := []byte(`{"pad":"` + strings.Repeat("p", 64*1024-len(`{"pad":""}`)) + `"}`)
	if len(atLimit) != 64*1024 {
		t.Fatalf("start body length = %d, want 65536", len(atLimit))
	}
	code, resp := f.call(t, http.MethodPost, path, atLimit, nil)
	if code != http.StatusOK {
		t.Fatalf("start at 64 KiB: code %d body %s", code, resp)
	}
	over := append(atLimit, 'p')
	if len(over) != 64*1024+1 {
		t.Fatalf("start body over length = %d", len(over))
	}
	code, resp = f.call(t, http.MethodPost, path, over, nil)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("start over 64 KiB: code %d, want 413", code)
	}
}
