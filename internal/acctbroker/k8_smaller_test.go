package acctbroker

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestK8RefusedClosedItemKeepsOrderOpen(t *testing.T) {
	f := newUsageFixture(t)
	raw, _ := json.Marshal(map[string]any{
		"window_start": 1800000000 - 60,
		"window_end":   1800000000,
		"items": []map[string]any{
			{"sandbox_id": "sbx-2", "order_id": "ord-2", "account_id": "acc-2", "cpu": 9, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": true},
		},
	})
	code, _, _, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	order, err := f.store.GetOrder(context.Background(), "ord-2")
	if err != nil {
		t.Fatal(err)
	}
	if order.State != OrderOpen {
		t.Fatalf("a refused closed item closed the order: state = %s", order.State)
	}
	raw2, _ := json.Marshal(map[string]any{
		"window_start": 1800000000 - 120,
		"window_end":   1800000000 - 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-2", "order_id": "ord-2", "account_id": "acc-2", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": true},
		},
	})
	code2, _, _, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw2)
	if err != nil || code2 != 200 {
		t.Fatalf("handle usage accepted closed: %d %v", code2, err)
	}
	order, _ = f.store.GetOrder(context.Background(), "ord-2")
	if order.State != OrderClosed {
		t.Fatalf("an accepted closed item did not close the order: state = %s", order.State)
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
	l := &Listing{AppID: "prov-1", URL: "https://localhost:" + fmt.Sprint(srv.Listener.Addr().(*net.TCPAddr).Port)}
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

func TestK8WindowEndFarAheadAnswers425(t *testing.T) {
	f := newUsageFixture(t)
	raw := []byte(`{"window_start":1800000000,"window_end":1800000060,"items":[]}`)
	code, respBody, _, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBody
	if code != http.StatusTooEarly {
		t.Fatalf("window_end 10 minutes ahead: code %d, want 425", code)
	}
}

func TestK8NetguardRefusedRangesAndPorts(t *testing.T) {
	for _, u := range []string{
		"https://100.64.1.1",
		"https://198.18.0.5",
		"https://240.1.2.3",
		"https://[64:ff9b::192.0.2.33]",
		"https://[::ffff:10.1.2.3]",
		"https://[::ffff:127.0.0.1]",
		"https://provider.example:80",
		"https://provider.example:21",
		"https://provider.example:1023",
	} {
		if err := validateProviderURL(u); err == nil {
			t.Fatalf("validateProviderURL accepted %s", u)
		}
	}
	for _, u := range []string{
		"https://provider.example",
		"https://provider.example:443",
		"https://provider.example:1024",
		"https://provider.example:65535",
	} {
		if err := validateProviderURL(u); err != nil {
			t.Fatalf("validateProviderURL refused %s: %v", u, err)
		}
	}
	for _, s := range []string{"100.64.1.1", "198.18.0.5", "240.1.2.3", "64:ff9b::192.0.2.33", "::ffff:10.1.2.3"} {
		ip, err := netip.ParseAddr(s)
		if err != nil {
			t.Fatal(err)
		}
		if !badAddr(ip) {
			t.Fatalf("the dialer guard accepts %s", s)
		}
	}
}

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

func k8Listing(t *testing.T, f *userFixture, appID, url string, rate appauth.Rate) {
	t.Helper()
	now := f.br.Now()
	l := &Listing{AppID: appID, URL: url, Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: "0xownerk8", Nonce: "nk8", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: rate, SealedOnly: false, BrokerAppID: "broker-1",
		FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
}
