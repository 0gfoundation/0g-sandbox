package acctbroker

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func mustPinTransport(t *testing.T, pin string) *http.Transport {
	t.Helper()
	tr, err := pinnedTransport([]string{pin})
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestSubmitListingRefusesHTTPURL(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", func(b map[string]any) { b["url"] = "http://prov-1.example" }, nil)
	assertCode(t, body, http.StatusBadRequest)
}

func TestSubmitListingRefusesPrivateHostURL(t *testing.T) {
	f := newListingFixture(t)
	for _, u := range []string{
		"https://127.0.0.1:9443",
		"https://10.1.2.3",
		"https://192.168.0.10",
		"https://169.254.169.254",
		"https://[fe80::1]",
		"https://0.0.0.0",
	} {
		body := f.submit("prov-1", func(b map[string]any) { b["url"] = u }, nil)
		if statusOf(body) != http.StatusBadRequest {
			t.Fatalf("url %s: status %d", u, statusOf(body))
		}
	}
}

func TestSubmitListingRefusesWrongRegistry(t *testing.T) {
	f := newListingFixture(t)
	body := f.submit("prov-1", func(b map[string]any) { b["registry"] = "0x9999999999999999999999999999999999999999" }, nil)
	assertCode(t, body, http.StatusBadRequest)
}

func TestSubmitListingOwnerReadFromChainNotCache(t *testing.T) {
	f := newListingFixture(t)
	assertCode(t, f.submit("prov-1", nil, nil), http.StatusOK)
	nextOwner, _ := crypto.GenerateKey()
	f.br.OwnerReader.(*fakeRegistry).owners["prov-1"] = crypto.PubkeyToAddress(nextOwner.PublicKey)
	old := f.submit("prov-1", func(b map[string]any) { b["nonce"] = strings.Repeat("f", 32) }, nil)
	assertCode(t, old, http.StatusUnauthorized)
	fresh := f.submit("prov-1", func(b map[string]any) { b["nonce"] = strings.Repeat("g", 32) }, nextOwner)
	assertCode(t, fresh, http.StatusOK)
}

func TestRefreshUpdatesRateAndFlags(t *testing.T) {
	f := newListingFixture(t)
	assertCode(t, f.submit("prov-1", nil, nil), http.StatusOK)
	f.br.InfoClient.(*fakeInfo).infos[f.url] = &ProviderInfo{
		BrokerAppID: "broker-1",
		Rate:        appauth.Rate{CPUKSecMicros: 777, MemGBKSecMicros: 888, DiskGBKMinMicros: 999},
		SealedOnly:  true,
	}
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.Rate.CPUKSecMicros != 777 || l.Rate.MemGBKSecMicros != 888 || l.Rate.DiskGBKMinMicros != 999 {
		t.Fatalf("rate not refreshed: %+v", l.Rate)
	}
	if !l.SealedOnly {
		t.Fatal("sealed_only not refreshed")
	}
}

func TestGatewayDoesNotFollowRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect target reached")
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirector.Close()
	key, _ := crypto.GenerateKey()
	l := &Listing{AppID: "prov-1", URL: redirector.URL}
	gw := NewGateway(key, "broker-1", false)
	status, _, err := gw.Forward(context.Background(), l, http.MethodGet, "/api/sandbox", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusFound {
		t.Fatalf("status = %d, want 302 without following", status)
	}
}

func TestPinnedGatewayRefusesHTTPTarget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	key, _ := crypto.GenerateKey()
	gw := NewGateway(key, "broker-1", true)
	gw.SetPinSource(func(ctx context.Context, appID string) ([]string, error) { return []string{"00"}, nil })
	l := &Listing{AppID: "prov-1", URL: srv.URL}
	if _, _, err := gw.Forward(context.Background(), l, http.MethodGet, "/api/sandbox", nil, nil); err == nil {
		t.Fatal("http target accepted by pinned gateway")
	}
}

func TestPinnedGatewayRefusesPrivateTarget(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer tlsSrv.Close()
	key, _ := crypto.GenerateKey()
	goodPin := pinOf(t, tlsSrv.Certificate())
	gw := NewGateway(key, "broker-1", true)
	gw.SetPinSource(func(ctx context.Context, appID string) ([]string, error) { return []string{goodPin}, nil })
	literal := &Listing{AppID: "prov-1", URL: tlsSrv.URL}
	_, _, err := gw.Forward(context.Background(), literal, http.MethodGet, "/api/sandbox", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "public host") {
		t.Fatalf("ip-literal target: err = %v", err)
	}
	local := &Listing{AppID: "prov-1", URL: strings.Replace(tlsSrv.URL, "127.0.0.1", "localhost", 1)}
	_, _, err = gw.Forward(context.Background(), local, http.MethodGet, "/api/sandbox", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "private address") {
		t.Fatalf("loopback-resolving target: err = %v", err)
	}
}

func TestPinnedTransportVerifiesPins(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"id":"sbx-1"}`))
	}))
	defer tlsSrv.Close()
	goodPin := pinOf(t, tlsSrv.Certificate())
	addr := tlsSrv.Listener.Addr().String()
	dial := func(pins []string) error {
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			return err
		}
		defer conn.Close()
		tlsConn := tls.Client(conn, mustPinTransport(t, pins[0]).TLSClientConfig.Clone())
		defer tlsConn.Close()
		return tlsConn.Handshake()
	}
	if err := dial([]string{strings.Repeat("ab", 32)}); err == nil {
		t.Fatal("wrong pin accepted")
	}
	if err := dial([]string{goodPin}); err != nil {
		t.Fatalf("correct pin rejected: %v", err)
	}
}

func TestCreateForwardsUserBodyMinusBrokerFields(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		delete(b, "name")
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lastCreateBodyOf(f)), &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["name"]; ok {
		t.Fatalf("provider body carries a name the user did not send: %s", lastCreateBodyOf(f))
	}
	if _, ok := got["provider_app_id"]; ok {
		t.Fatalf("provider body carries provider_app_id: %s", lastCreateBodyOf(f))
	}
	if _, ok := got["providers"]; ok {
		t.Fatalf("provider body carries providers: %s", lastCreateBodyOf(f))
	}
	if _, ok := got["max_rate"]; ok {
		t.Fatalf("provider body carries max_rate: %s", lastCreateBodyOf(f))
	}
	if got["snapshot"] != "agentdna-base" {
		t.Fatalf("provider body = %s", lastCreateBodyOf(f))
	}
}

func TestCreateTimeoutLeavesPlacingAndReaperSettles(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	now := time.Unix(1800000000, 0)
	f.br.Now = func() time.Time { return now }
	sg := &scriptGateway{}
	f.br.ProviderGateway = sg
	sg.resps = append(sg.resps, scriptResp{err: errTimeout{}})
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" }), nil)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("create: %d", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderPlacing {
		t.Fatalf("timed-out order state = %+v", orders)
	}
	sg.resps = append(sg.resps, scriptResp{status: 200, body: `{"id":"sbx-late","cpu":2,"memory":4,"disk":10}`})
	now = now.Add(200 * time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, _ := f.store.GetOrder(context.Background(), orders[0].ID)
	if after.State != OrderAbandoned {
		t.Fatalf("order after reaper = %s", after.State)
	}
	if len(sg.calls) != 3 || sg.calls[2].method != http.MethodDelete {
		t.Fatalf("reaper calls = %+v", sg.calls)
	}
	pending, err := f.store.ListPlacingForwards(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("placing forwards left: %+v", pending)
	}
}

func TestCreateProvider400GoesBackToUserWithoutSecondCandidate(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.failMode = "400"
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("code = %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["error"] != "boom" {
		t.Fatalf("body = %s", body)
	}
	if f.prov2.creates.Load() != 0 {
		t.Fatalf("second candidate tried: %d", f.prov2.creates.Load())
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders = %+v", orders)
	}
}

func TestDeleteClosesOrderAtOnceAndLandsViaTheQueue(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	f.prov1.failMode = "delete_503"
	code2, _ := f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, nil)
	if code2 == 0 {
		t.Fatal("no answer")
	}
	after, _ := f.store.GetOrder(context.Background(), orders[0].ID)
	if after.State != OrderClosed {
		t.Fatalf("order after delete = %s", after.State)
	}
	before := f.prov1.deletes.Load()
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.prov1.deletes.Load() != before+1 {
		t.Fatalf("delete not retried by the queue: %d -> %d", before, f.prov1.deletes.Load())
	}
	f.prov1.failMode = ""
	when := f.br.Now().Unix() + 3600
	due, err := f.store.DueProviderDeletes(context.Background(), when+3600)
	_ = due
	if err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.prov1.deletes.Load(); got != before+1 {
		t.Fatalf("the retry ran before the clock allowed it: %d", got)
	}
	f.br.Now = func() time.Time { return time.Unix(when, 0) }
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.prov1.deletes.Load(); got != before+2 {
		t.Fatalf("delete never landed after recovery: %d", got)
	}
}

func TestProviderGarbageIsNotReturnedVerbatim(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	f.prov1.failMode = "garbage_get"
	code2, body2 := f.call(t, http.MethodGet, "/api/sandbox/"+sbx, nil, nil)
	if code2 != http.StatusBadGateway {
		t.Fatalf("garbage get: %d %q", code2, body2)
	}
	f.prov1.failMode = "garbage_create"
	code3, body3 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" }), nil)
	if code3 != http.StatusBadGateway {
		t.Fatalf("garbage create: %d %q", code3, body3)
	}
}

type errTimeout struct{}

func (errTimeout) Error() string { return "gateway timeout" }

type scriptResp struct {
	status int
	body   string
	err    error
}

type scriptCall struct {
	method string
	path   string
}

type scriptGateway struct {
	mu    sync.Mutex
	resps []scriptResp
	calls []scriptCall
}

func (s *scriptGateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, scriptCall{method: method, path: pathAndQuery})
	if len(s.resps) == 0 {
		return 0, nil, errTimeout{}
	}
	r := s.resps[0]
	s.resps = s.resps[1:]
	if r.err != nil {
		return 0, nil, r.err
	}
	return r.status, []byte(r.body), nil
}

var _ ProviderGateway = (*scriptGateway)(nil)

func lastCreateBodyOf(f *userFixture) string {
	v := f.prov1.lastCreateBody.Load()
	if v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

var _ = fmt.Sprintf
