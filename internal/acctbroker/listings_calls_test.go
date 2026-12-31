package acctbroker

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
)

func TestD5ALimitThatIsPresentIsAppliedToTheRemainingProviders(t *testing.T) {
	cases := []struct {
		name             string
		body             map[string]any
		wantCode         int
		wantProvider     string
		wantExcludedRate float64
	}{
		{"providers names one", map[string]any{"providers": []string{"prov-2"}}, http.StatusOK, "prov-2", 0},
		{"max rate present field only", map[string]any{"max_rate": map[string]any{"cpu_ksec_micros": 500}}, http.StatusOK, "prov-1", 0},
		{"max hourly admits the cheapest", map[string]any{"max_hourly_micros": 10000000}, http.StatusOK, "prov-1", 0},
		{"max rate below every provider", map[string]any{"max_rate": map[string]any{"mem_gb_ksec_micros": 50}}, http.StatusConflict, "", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
			body := map[string]any{"snapshot": "agentdna-base"}
			for k, v := range tc.body {
				body[k] = v
			}
			raw, _ := json.Marshal(body)
			code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
			if code != tc.wantCode {
				t.Fatalf("code = %d body %s, want %d", code, resp, tc.wantCode)
			}
			var parsed map[string]any
			json.Unmarshal(resp, &parsed)
			if tc.wantCode == http.StatusOK {
				if parsed["provider_app_id"] != tc.wantProvider {
					t.Fatalf("provider = %v body %s", parsed["provider_app_id"], resp)
				}
				return
			}
			if parsed["error"] != "no_provider" {
				t.Fatalf("body = %s", resp)
			}
			excluded, _ := parsed["excluded"].(map[string]any)
			if excluded["max_rate"] != tc.wantExcludedRate {
				t.Fatalf("excluded = %v body %s", excluded, resp)
			}
		})
	}
}

type e3Info struct {
	mu    sync.Mutex
	infos map[string]*ProviderInfo
	snaps map[string][]SnapshotSize
	hang  map[string]chan struct{}
	calls map[string]*atomic.Int64
	asked atomic.Int64
}

func TestAProviderThatMovesAllTheTimeHoldsUpNobody(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "mover", AdmissionAdmitted)
	w.br.InfoClient = &movingInfo{e3Info: w.web, moved: func(round int64) {
		if round < 200 {
			w.br.checkNow(context.Background(), "mover", fmt.Sprintf("https://mover-%d.example", round))
		}
	}}
	w.pass(t)
	if n := w.br.InfoClient.(*movingInfo).round.Load(); n != int64(addressesInARow) {
		t.Fatalf("one check asked it %d times", n)
	}
}

func TestNoConnectionToAProviderStaysOpen(t *testing.T) {
	providerCert, providerLeaf := selfSignedCert(t, "closing-provider")
	var made, closed atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"sbx-1","state":"started"}`))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{providerCert}, MinVersion: tls.VersionTLS12}
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			made.Add(1)
		case http.StateClosed:
			closed.Add(1)
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	gw := plainDialGateway(t, mustECDSA(t), []string{pinOf(t, providerLeaf)})
	l := &Listing{AppID: "prov-1",
		URL: "https://localhost:" + fmt.Sprint(srv.Listener.Addr().(*net.TCPAddr).Port)}
	for i := 0; i < 3; i++ {
		if _, _, err := gw.Forward(context.Background(), l, http.MethodGet, "/api/sandbox", nil, nil); err != nil {
			t.Fatalf("forward %d: %v", i, err)
		}
	}
	for end := time.Now().Add(5 * time.Second); closed.Load() != 3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections made, %d closed, want 3 and 3", made.Load(), closed.Load())
		}
	}
}

func TestR7bProviderAnswerLimitIs1MiB(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.answerExtra = (1 << 20) - 600
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("create with a provider answer at 1 MiB: code %d", code)
	}
	f2 := newUserFixture(t)
	f2.addListings()
	f2.br.ProviderGateway = NewGateway(f2.br.Key, f2.br.AppID, false)
	f2.prov1.answerExtra = 1 << 20
	code2, resp2 := f2.call(t, http.MethodPost, "/api/sandbox", createBody(f2, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code2 != http.StatusGatewayTimeout {
		t.Fatalf("create with a provider answer over 1 MiB: code %d body %s, want 504 create_unanswered", code2, resp2)
	}
	orders, _ := f2.store.ListOrdersByAccount(t.Context(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderPlacing {
		t.Fatalf("orders after an oversized provider answer = %+v, want placing for the reaper", orders)
	}
}

func TestR7bOneProvidersDuplicateNamesDoNotFreezeThePass(t *testing.T) {
	f := newR7bListingsFixture(t)
	f.srvB.snaps.Store(`[{"name":"dup","state":"active","cpu":2,"mem":4,"disk":10},
		{"name":"dup","state":"active","cpu":8,"mem":8,"disk":10},
		{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10}]`)
	f.srvA.rate.Store(111)
	f.srvC.rate.Store(333)
	rates := r7bRefreshedRates(t, f)
	if rates["prov-a"] != 111 || rates["prov-c"] != 333 {
		t.Fatalf("a duplicate snapshot list froze the pass for its neighbours: %v", rates)
	}
	if rates["prov-b"] != 200 || rates["prov-b_state"] == 1 {
		t.Fatalf("the duplicate-listing provider was suspended: %v", rates)
	}
	snaps, err := f.store.AllProviderSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snaps["prov-b"]["dup"].CPU != 2 {
		t.Fatalf("the duplicate did not keep the first entry: %v", snaps["prov-b"])
	}
	f.srvB.failList.Store(true)
	f.srvA.rate.Store(222)
	f.srvC.rate.Store(444)
	rates = r7bRefreshedRates(t, f)
	if rates["prov-a"] != 222 || rates["prov-c"] != 444 {
		t.Fatalf("a failing snapshot list after duplicates still froze the pass for its neighbours: %v", rates)
	}
	if rates["prov-b_state"] != 0 || rates["prov-b"] != 200 {
		t.Fatalf("one failing list changed the suspended listing before three failures: %v", rates)
	}
}

func TestAR4ProviderThatDoesNotAnswerCostsItsOwnSandboxesUnknown(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), ar4OpenOrder("ord-a", "prov-1", "sbx-1")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateOrder(context.Background(), ar4OpenOrder("ord-b", "prov-2", "sbx-2")); err != nil {
		t.Fatal(err)
	}
	gw := &ar4Gateway{lists: map[string]string{
		"prov-1": `[{"id":"sbx-1","name":"one","state":"started","labels":{"a":"b"}}]`,
		"prov-2": "down",
	}}
	f.br.ProviderGateway = gw
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	sandboxes, _ := parsed["sandboxes"].([]any)
	if len(sandboxes) != 2 {
		t.Fatalf("sandboxes = %v", parsed["sandboxes"])
	}
	states := map[string]string{}
	for _, entry := range sandboxes {
		sb, _ := entry.(map[string]any)
		states[fmt.Sprint(sb["id"])] = fmt.Sprint(sb["state"])
	}
	if states["sbx-1"] != "started" {
		t.Fatalf("prov-1's sandbox = %v", states)
	}
	if states["sbx-2"] != "unknown" {
		t.Fatalf("prov-2's sandbox = %v", states)
	}
	for _, entry := range sandboxes {
		sb, _ := entry.(map[string]any)
		if sb["id"] == "sbx-1" && (sb["provider_app_id"] != "prov-1" || sb["cpu"] != float64(2)) {
			t.Fatalf("sandbox entry = %v", sb)
		}
	}
}

func TestB11AProviderThatCannotBeReachedIsProviderUnreachable(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, resp)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		return 502, nil, fmt.Errorf("dial failed")
	}
	f.br.ProviderGateway = gw
	code, hdr, body := b11Authed(t, f, http.MethodGet, "/api/sandbox/"+sbx, nil)
	b11AssertError(t, code, hdr, body, http.StatusBadGateway, "provider_unreachable")
}

func TestB11ProviderErrorShapesKeepTheirCause(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, resp)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	long := strings.Repeat("a", 10000)
	longPayload, err := json.Marshal(map[string]any{"message": long + "\n\x01\n" + long})
	if err != nil {
		t.Fatal(err)
	}
	shapes := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantError  string
		wantNoEnv  bool
	}{
		{"message and error", http.StatusBadRequest,
			`{"statusCode":400,"error":"Bad Request","message":"Sandbox failed to start: X"}`,
			http.StatusBadRequest, "Sandbox failed to start: X", false},
		{"only message", http.StatusBadRequest, `{"message":"only message"}`,
			http.StatusBadRequest, "only message", false},
		{"only error", http.StatusBadRequest, `{"error":"only error"}`,
			http.StatusBadRequest, "only error", false},
		{"message as a list with error", http.StatusBadRequest, `{"message":["a","list"],"error":"fallback"}`,
			http.StatusBadRequest, "fallback", false},
		{"long message with controls", http.StatusBadRequest, string(longPayload),
			http.StatusBadRequest, strings.Repeat("a", 300), false},
		{"empty error body", http.StatusBadRequest, `{}`,
			http.StatusBadRequest, "provider_error", false},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			gw := &b9Gateway{}
			body := []byte(shape.body)
			gw.script = func(c b9Call) (int, []byte, error) { return shape.status, body, nil }
			f.br.ProviderGateway = gw
			code, hdr, resp := b11Authed(t, f, http.MethodGet, "/api/sandbox/"+sbx, nil)
			b11AssertError(t, code, hdr, resp, shape.wantStatus, shape.wantError)
		})
	}
}

func TestB6TheProviderErrorTextIsCleanedAndCapped(t *testing.T) {
	long := strings.Repeat("x", 230) + "\x01\n" + strings.Repeat("y", 30)
	payload, err := json.Marshal(map[string]any{"error": long})
	if err != nil {
		t.Fatal(err)
	}
	code, parsed, body := b6TryProviders(t, func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-1" {
			return http.StatusServiceUnavailable, payload, nil
		}
		return http.StatusConflict, []byte(`{"error":"rate_mismatch","rate":{"cpu_ksec_micros":1,"mem_gb_ksec_micros":2,"disk_gb_kmin_micros":3}}`), nil
	})
	if code != http.StatusConflict {
		t.Fatalf("code = %d body %s", code, body)
	}
	b6WantTried(t, parsed, []map[string]any{
		{"provider_app_id": "prov-1", "status": float64(503), "error": strings.Repeat("x", 200)},
		{"provider_app_id": "prov-2", "status": float64(409), "error": "rate_mismatch"},
	})
}
