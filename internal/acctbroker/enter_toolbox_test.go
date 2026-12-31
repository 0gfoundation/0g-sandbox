package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func enterTestFixture(t *testing.T) *userFixture {
	t.Helper()
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	return f
}

func enterLive(t *testing.T, f *userFixture) (*httptest.Server, string) {
	t.Helper()
	if f.br.ProviderGateway == nil {
		f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	}
	srv := httptest.NewServer(f.br.Handler())
	t.Cleanup(srv.Close)
	return srv, srv.URL
}

func makeAccountKey(t *testing.T, f *userFixture, accountID, principalID string) *ecdsa.PrivateKey {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: accountID, PrincipalID: principalID, KeyID: addr, Products: []string{"sandbox"}}
	return key
}

func seedOpenOrder(t *testing.T, f *userFixture, provider, accountID, principalID, keyAddr, sandboxID string) {
	t.Helper()
	now := f.br.Now().Unix()
	order := &Order{ID: "ord-" + sandboxID, ProviderAppID: provider, AccountID: accountID, PrincipalID: principalID,
		KeyID: keyAddr, CPU: 2, MemGB: 4, DiskGB: 10, Rate: b9Rate100(),
		State: OrderPlacing, CreatedAt: now, UpdatedAt: now}
	if err := f.store.PlaceOrder(t.Context(), order, now+600, now, []byte(`{}`), []byte(`{}`), KeyState{}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderOpen(t.Context(), order.ID, sandboxID, 2, 4, 10, b9Rate100(), f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
}

func badProductKey(t *testing.T, f *userFixture) *ecdsa.PrivateKey {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: addr, Products: []string{"billing"}}
	return key
}

func hangAt(t *testing.T, f *userFixture, client *http.Client, base, sandbox string, key *ecdsa.PrivateKey, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		path := "/api/toolbox/" + sandbox + "/x"
		hdr := f.signUserReq(t, http.MethodPost, path, []byte(`{"m":"MARKER"}`), key)
		go func() {
			req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(`{"m":"MARKER"}`))
			if err != nil {
				return
			}
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			resp, err := client.Do(req)
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
}

func toolboxEcho(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("provider echo is not json: %s", body)
	}
	return m
}

func toolboxWaitSeen(t *testing.T, p *fakeProviderServer, want int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if p.enterSeen.Load() >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the provider saw only %d of %d requests", p.enterSeen.Load(), want)
}

func liveSignedRequest(t *testing.T, f *userFixture, method, base, path string, body []byte, key *ecdsa.PrivateKey) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range f.signUserReq(t, method, path, body, key) {
		req.Header.Set(k, v)
	}
	return req
}

func TestToolboxForwardsAsTheUserWroteIt(t *testing.T) {
	f := enterTestFixture(t)
	sbx := enterSandboxAt(t, f, "prov-1")
	f.prov1.toolboxHeaders.Store(map[string]string{
		"X-Evil": "no", "Set-Cookie": "stolen=1", "Server": "provider",
		"Content-Disposition": `attachment; filename="out.bin"`,
		"Cache-Control":       "no-store",
	})
	clientBody := `{"command":"echo hi"}`
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			path := "/api/toolbox/" + sbx + "/toolbox/process/a%7Eb/execute?stream=1&x=a%20b"
			rec, _ := enterDo(t, f, method, path, []byte(clientBody), f.signUserReq(t, method, path, []byte(clientBody), f.key))
			if rec.Code != 218 {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			m := toolboxEcho(t, rec.Body.Bytes())
			if m["method"] != method || m["path"] != "/api/toolbox/"+sbx+"/toolbox/process/a%7Eb/execute" || m["query"] != "stream=1&x=a%20b" {
				t.Fatalf("forwarded %v", m)
			}
			if method != http.MethodGet && m["body"] != clientBody {
				t.Fatalf("body %v", m["body"])
			}
			if m["seenAppID"] != true {
				t.Fatalf("the provider saw no app-signed request: %v", m)
			}
			for _, name := range []string{"Content-Type", "Content-Disposition", "Cache-Control"} {
				if rec.Header().Get(name) == "" {
					t.Fatalf("header %s was not passed", name)
				}
			}
			if rec.Header().Get("X-Evil") != "" || rec.Header().Get("Set-Cookie") != "" || rec.Header().Get("Server") != "" {
				t.Fatalf("headers beyond the four passed: %v", rec.Header())
			}
		})
	}
}

func TestToolboxRefusesTheWrongAskersAndUpgrades(t *testing.T) {
	f := enterTestFixture(t)
	sbx := enterSandboxAt(t, f, "prov-1")
	seedOpenOrder(t, f, "prov-1", "acc-2", "pr-2", strings.ToLower(otherKey().Hex()), "sbx-acc2-1")
	rows := []struct {
		name string
		path string
		key  *ecdsa.PrivateKey
		hdr  map[string]string
		want int
		code string
	}{
		{"another account", "/api/toolbox/" + sbx + "/x", otherKeyPriv(), nil, http.StatusNotFound, "not_found"},
		{"unknown sandbox", "/api/toolbox/nope/x", nil, nil, http.StatusNotFound, "not_found"},
		{"placing order", "/api/toolbox/ord-place/x", nil, nil, http.StatusNotFound, "not_found"},
		{"upgrade", "/api/toolbox/" + sbx + "/x", nil, map[string]string{"Upgrade": "websocket"}, http.StatusForbidden, "not_offered"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			key := f.key
			if row.key != nil {
				key = row.key
			}
			hdr := f.signUserReq(t, http.MethodPost, row.path, []byte{}, key)
			for k, v := range row.hdr {
				hdr[k] = v
			}
			rec, _ := enterDo(t, f, http.MethodPost, row.path, []byte{}, hdr)
			if rec.Code != row.want || enterCode(t, rec.Body.Bytes()) != row.code {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			if f.prov1.enterSeen.Load() != 0 {
				t.Fatalf("the provider was called %d times", f.prov1.enterSeen.Load())
			}
		})
	}
	rec, _ := enterDo(t, f, http.MethodPost, "/api/toolbox/"+sbx+"/x", []byte{},
		f.signUserReq(t, http.MethodPost, "/api/toolbox/"+sbx+"/x", []byte{}, badProductKey(t, f)))
	if rec.Code != http.StatusForbidden || enterCode(t, rec.Body.Bytes()) != "key_not_usable" {
		t.Fatalf("an unusable key: %d %s", rec.Code, rec.Body.String())
	}
	if f.prov1.enterSeen.Load() != 0 {
		t.Fatalf("the unusable key reached the provider")
	}
}

func TestToolboxRefusesDotSegmentsInEverySpelling(t *testing.T) {
	f := enterTestFixture(t)
	sbx := enterSandboxAt(t, f, "prov-1")
	rows := []struct {
		path string
		want int
	}{
		{"/api/toolbox/" + sbx + "/%2e%2e/x", http.StatusBadRequest},
		{"/api/toolbox/" + sbx + "/%252e%252e/x", http.StatusBadRequest},
		{"/api/toolbox/" + sbx + "/%2E%2E/x", http.StatusBadRequest},
		{"/api/toolbox/" + sbx + "/a/%2e/x", http.StatusBadRequest},
		{"/api/toolbox/" + sbx + "/../x", http.StatusMovedPermanently},
		{"/api/toolbox/" + sbx + "/./x", http.StatusMovedPermanently},
		{"/api/toolbox/" + sbx + "//x", http.StatusMovedPermanently},
	}
	for _, row := range rows {
		t.Run(row.path, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, "http://broker"+row.path, strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range f.signUserReq(t, http.MethodPost, row.path, []byte("{}"), f.key) {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			f.br.Handler().ServeHTTP(rec, req)
			if rec.Code != row.want {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			if f.prov1.enterSeen.Load() != 0 {
				t.Fatalf("the provider saw the path")
			}
		})
	}
}

func TestToolboxBodyLimitIsEightMiB(t *testing.T) {
	f := enterTestFixture(t)
	sbx := enterSandboxAt(t, f, "prov-1")
	eight := make([]byte, 8<<20)
	path := "/api/toolbox/" + sbx + "/x"
	rec, _ := enterDo(t, f, http.MethodPost, path, eight, f.signUserReq(t, http.MethodPost, path, eight, f.key))
	if rec.Code != 218 {
		t.Fatalf("eight mebibytes: status %d body %s", rec.Code, rec.Body.String())
	}
	tooBig := append(append([]byte{}, eight...), 'x')
	rec, read := enterDo(t, f, http.MethodPost, path, tooBig, f.signUserReq(t, http.MethodPost, path, tooBig, f.key))
	if rec.Code != http.StatusRequestEntityTooLarge || enterCode(t, rec.Body.Bytes()) != "too_large" {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if read > toolboxBodyLimit+1 {
		t.Fatalf("the broker held %d bytes of a too large body", read)
	}
}

func TestToolboxAProvider401Is502(t *testing.T) {
	f := enterTestFixture(t)
	sbx := enterSandboxAt(t, f, "prov-1")
	f.prov1.toolboxMode.Store("401")
	path := "/api/toolbox/" + sbx + "/x"
	rec, _ := enterDo(t, f, http.MethodPost, path, []byte("{}"), f.signUserReq(t, http.MethodPost, path, []byte("{}"), f.key))
	if rec.Code != http.StatusBadGateway || enterCode(t, rec.Body.Bytes()) != "provider_unreachable" {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestToolboxAProviderThatVanishesIs502(t *testing.T) {
	f := enterTestFixture(t)
	sbx := enterSandboxAt(t, f, "prov-1")
	f.srv1.Close()
	path := "/api/toolbox/" + sbx + "/x"
	rec, _ := enterDo(t, f, http.MethodPost, path, []byte("{}"), f.signUserReq(t, http.MethodPost, path, []byte("{}"), f.key))
	if rec.Code != http.StatusBadGateway || enterCode(t, rec.Body.Bytes()) != "provider_unreachable" {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
}

func TestToolboxStopsAtTheAnswerLimitByCutting(t *testing.T) {
	if enterAnswerLimit != int64(256<<20) {
		t.Fatalf("the answer limit was left at %d by another test", enterAnswerLimit)
	}
	f := enterTestFixture(t)
	srv, base := enterLive(t, f)
	sbx := enterSandboxAt(t, f, "prov-1")
	req := liveSignedRequest(t, f, http.MethodPost, base, "/api/toolbox/"+sbx+"/x", []byte("{}"), f.key)
	f.prov1.toolboxMode.Store("big")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	n, readErr := io.Copy(io.Discard, resp.Body)
	if n <= 0 {
		t.Fatalf("nothing arrived")
	}
	if readErr == nil {
		t.Fatalf("a short file arrived instead of a broken transfer")
	}
	if n < enterAnswerLimit {
		t.Fatalf("the user received only %d bytes", n)
	}
}

func TestToolboxStopsCleanlyAtTheAnswerLimit(t *testing.T) {
	if enterAnswerLimit != int64(256<<20) {
		t.Fatalf("the answer limit was left at %d by another test", enterAnswerLimit)
	}
	f := enterTestFixture(t)
	srv, base := enterLive(t, f)
	sbx := enterSandboxAt(t, f, "prov-1")
	req := liveSignedRequest(t, f, http.MethodPost, base, "/api/toolbox/"+sbx+"/x", []byte("{}"), f.key)
	f.prov1.toolboxMode.Store("exact")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	n, readErr := io.Copy(io.Discard, resp.Body)
	if n != enterAnswerLimit || readErr != nil {
		t.Fatalf("the user received %d bytes with %v", n, readErr)
	}
}

func TestToolboxCutsAtTheTimeLimit(t *testing.T) {
	oldSpan := enterStreamSpan
	enterStreamSpan = 300 * time.Millisecond
	t.Cleanup(func() { enterStreamSpan = oldSpan })
	f := enterTestFixture(t)
	srv, base := enterLive(t, f)
	sbx := enterSandboxAt(t, f, "prov-1")
	gate := make(chan struct{})
	f.prov1.enterGate.Store(gate)
	t.Cleanup(func() { close(gate) })
	started := time.Now()
	req := liveSignedRequest(t, f, http.MethodPost, base, "/api/toolbox/"+sbx+"/x", []byte("{}"), f.key)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		body, _ := io.ReadAll(resp.Body)
		io.Copy(io.Discard, resp.Body)
		t.Fatalf("the provider sent no headers, a cut was not due: %d %s", resp.StatusCode, body)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the 502 took %s", took)
	}
}

func TestToolboxAUserWhoLeavesFreesThePlace(t *testing.T) {
	f := enterTestFixture(t)
	srv, base := enterLive(t, f)
	sbx := enterSandboxAt(t, f, "prov-1")
	gate := make(chan struct{})
	f.prov1.enterGate.Store(gate)
	defer close(gate)
	ctx, cancel := context.WithCancel(context.Background())
	path := "/api/toolbox/" + sbx + "/x"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range f.signUserReq(t, http.MethodPost, path, []byte("{}"), f.key) {
		req.Header.Set(k, v)
	}
	go func() { srv.Client().Do(req) }()
	toolboxWaitSeen(t, f.prov1, 1)
	cancel()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		f.br.enterMu.Lock()
		busy := f.br.enterPlaces["acc-1"]
		f.br.enterMu.Unlock()
		if busy == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the place stayed taken")
}

func TestToolboxTheNinthOfOneAccountWhileAnotherGetsIn(t *testing.T) {
	f := enterTestFixture(t)
	srv, base := enterLive(t, f)
	sbx := enterSandboxAt(t, f, "prov-1")
	otherKey2 := makeAccountKey(t, f, "acc-2", "pr-2")
	seedOpenOrder(t, f, "prov-2", "acc-2", "pr-2", strings.ToLower(crypto.PubkeyToAddress(otherKey2.PublicKey).Hex()), "sbx-acc2-9")
	gate := make(chan struct{})
	f.prov1.enterGate.Store(gate)
	defer close(gate)
	hangAt(t, f, srv.Client(), base, sbx, f.key, 8)
	toolboxWaitSeen(t, f.prov1, 8)
	path := "/api/toolbox/" + sbx + "/x"
	rec, _ := enterDo(t, f, http.MethodPost, path, []byte("{}"), f.signUserReq(t, http.MethodPost, path, []byte("{}"), f.key))
	if rec.Code != http.StatusTooManyRequests || enterCode(t, rec.Body.Bytes()) != "busy" || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("the ninth: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = enterDo(t, f, http.MethodPost, "/api/toolbox/sbx-acc2-9/x", []byte("{}"),
		f.signUserReq(t, http.MethodPost, "/api/toolbox/sbx-acc2-9/x", []byte("{}"), otherKey2))
	if rec.Code != 218 {
		t.Fatalf("the other account could not get in: %d %s", rec.Code, rec.Body.String())
	}
}

func TestToolboxTheSixtyFifthOfAll(t *testing.T) {
	f := enterTestFixture(t)
	srv, base := enterLive(t, f)
	sbx := enterSandboxAt(t, f, "prov-1")
	gate := make(chan struct{})
	f.prov1.enterGate.Store(gate)
	defer close(gate)
	client := srv.Client()
	keys := map[string]*ecdsa.PrivateKey{}
	for i := 3; i <= 10; i++ {
		acc := fmt.Sprintf("acc-%d", i)
		keys[acc] = makeAccountKey(t, f, acc, "pr-"+acc)
		seedOpenOrder(t, f, "prov-1", acc, "pr-"+acc, strings.ToLower(crypto.PubkeyToAddress(keys[acc].PublicKey).Hex()), fmt.Sprintf("sbx-%d", i))
	}
	for i := 3; i <= 10; i++ {
		hangAt(t, f, client, base, fmt.Sprintf("sbx-%d", i), keys[fmt.Sprintf("acc-%d", i)], 8)
	}
	toolboxWaitSeen(t, f.prov1, 64)
	rec, _ := enterDo(t, f, http.MethodPost, "/api/toolbox/"+sbx+"/x", []byte("{}"),
		f.signUserReq(t, http.MethodPost, "/api/toolbox/"+sbx+"/x", []byte("{}"), f.key))
	if rec.Code != http.StatusTooManyRequests || enterCode(t, rec.Body.Bytes()) != "busy" {
		t.Fatalf("the sixty-fifth: %d %s", rec.Code, rec.Body.String())
	}
}

type enterResolver struct{ signer common.Address }

func (r enterResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	return r.signer, nil, time.Unix(1<<40, 0), nil
}

func enterOwnProviderKey(t *testing.T, f *userFixture) *ecdsa.PrivateKey {
	t.Helper()
	provKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	f.br.Resolver = enterResolver{signer: crypto.PubkeyToAddress(provKey.PublicKey)}
	return provKey
}

func enterUsageReport(t *testing.T, f *userFixture, sandboxID string) []byte {
	t.Helper()
	orders, err := f.store.ListOrdersByAccount(t.Context(), "acc-1", OrderOpen)
	if err != nil {
		t.Fatal(err)
	}
	var order *Order
	for i := range orders {
		if orders[i].SandboxID == sandboxID {
			order = &orders[i]
		}
	}
	if order == nil {
		t.Fatalf("no open order for %s", sandboxID)
	}
	at := f.br.Now().Unix() / 60 * 60
	raw, _ := json.Marshal(map[string]any{"window_start": at - 60, "window_end": at, "items": []map[string]any{{
		"sandbox_id": sandboxID, "order_id": order.ID, "account_id": order.AccountID,
		"cpu": order.CPU, "mem_gb": order.MemGB, "disk_gb": order.DiskGB, "run_secs": 60, "present": true, "closed": false}}})
	return raw
}

func TestToolboxSixtyFourHangingTransfersCostNothingElse(t *testing.T) {
	logs := observerOf(t)
	f := enterTestFixture(t)
	provKey := enterOwnProviderKey(t, f)
	f.br.resolverCache = map[string]resolvedApp{}
	f.br.resolverCalls = map[string]*resolveCall{}
	f.br.appNonces = newTestNonceStore()
	srv, base := enterLive(t, f)
	sbx := enterSandboxAt(t, f, "prov-1")
	gate := make(chan struct{})
	f.prov1.enterGate.Store(gate)
	defer close(gate)
	client := srv.Client()
	otherKey2 := makeAccountKey(t, f, "acc-2", "pr-2")
	seedOpenOrder(t, f, "prov-1", "acc-2", "pr-2", strings.ToLower(crypto.PubkeyToAddress(otherKey2.PublicKey).Hex()), "sbx-acc2-h")
	var keys []*ecdsa.PrivateKey
	for i := 3; i <= 8; i++ {
		acc := fmt.Sprintf("acc-%d", i)
		keys = append(keys, makeAccountKey(t, f, acc, "pr-"+acc))
		seedOpenOrder(t, f, "prov-1", acc, "pr-"+acc, strings.ToLower(crypto.PubkeyToAddress(keys[i-3].PublicKey).Hex()), fmt.Sprintf("sbx-%d", i))
	}
	hangAt(t, f, client, base, sbx, f.key, 8)
	hangAt(t, f, client, base, "sbx-acc2-h", otherKey2, 8)
	for i := 3; i <= 8; i++ {
		hangAt(t, f, client, base, fmt.Sprintf("sbx-%d", i), keys[i-3], 8)
	}
	toolboxWaitSeen(t, f.prov1, 64)
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	report := enterUsageReport(t, f, sbx)
	req := liveAppRequest(t, f, provKey, base, report)
	sent := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		for _, line := range logs.All() {
			t.Logf("log: %s %s", line.Message, enterFieldText(line.Context))
		}
		t.Fatalf("the usage report was refused: %d %s", resp.StatusCode, body)
	}
	if took := time.Since(sent); took > time.Second {
		t.Fatalf("the usage report took %s", took)
	}
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatalf("the charge pass failed: %v", err)
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	for _, line := range logs.All() {
		text := line.Message + " " + enterFieldText(line.Context)
		if strings.Contains(text, "MARKER") || strings.Contains(text, "/toolbox/") || strings.Contains(text, "run_secs") {
			t.Fatalf("the log holds a path or a body: %s", text)
		}
	}
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > int64(64*(64<<10)) {
		t.Fatalf("the broker grew %d bytes for the report and the pass", grew)
	}
}

func liveAppRequest(t *testing.T, f *userFixture, provKey *ecdsa.PrivateKey, base string, report []byte) *http.Request {
	t.Helper()
	headers, err := appauth.SignWithNonce(provKey, "prov-1", "broker-1", http.MethodPost, "/v1/usage", report, nil, f.br.Now(), fmt.Sprintf("%032x", time.Now().UnixNano()))
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, base+"/v1/usage", strings.NewReader(string(report)))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func observerOf(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	observed, logs := observer.New(zap.InfoLevel)
	restore := zap.ReplaceGlobals(zap.New(observed))
	t.Cleanup(restore)
	return logs
}
