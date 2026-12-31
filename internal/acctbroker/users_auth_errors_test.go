package acctbroker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/crypto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"sync/atomic"
)

func b11Call(t *testing.T, f *userFixture, method, path string, body []byte, hdr map[string]string) (int, http.Header, []byte) {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	req, err := http.NewRequest(method, "http://broker"+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	res := rec.Result()
	return rec.Code, res.Header, rec.Body.Bytes()
}

type gMatrixFixture struct {
	*userFixture
	apps    map[string]*ecdsa.PrivateKey
	addrs   map[string]string
	calls   atomic.Int64
	creates atomic.Int64
}

func l3SignedHeaders(t *testing.T, f *userFixture, method, path string, body []byte, mutate func(map[string]any)) map[string]string {
	t.Helper()
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  time.Unix(1800000000, 0).Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("%064d", userNonceSeq.Add(1)),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(f.br.SignerAddress.Hex()),
	}
	if mutate != nil {
		mutate(msg)
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), f.key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	return map[string]string{
		"X-Wallet-Address":   f.addr,
		"X-Signed-Message":   base64.StdEncoding.EncodeToString(rawMsg),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}
}

func newGMatrixFixture(t *testing.T) *gMatrixFixture {
	f := newUserFixture(t)
	f.addListings()
	m := &gMatrixFixture{userFixture: f, apps: map[string]*ecdsa.PrivateKey{}, addrs: map[string]string{}}
	names := []string{"app-granted", "app-ended", "app-revoked", "app-other", "app-otherkey", "app-second"}
	entries := ""
	for _, name := range names {
		key, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		m.apps[name] = key
		m.addrs[name] = strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
		entries += name + "=" + m.addrs[name] + ","
	}
	m.apps["self"] = f.key
	m.addrs["self"] = f.addr
	strangerKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	m.apps["stranger"] = strangerKey
	m.addrs["stranger"] = strings.ToLower(crypto.PubkeyToAddress(strangerKey.PublicKey).Hex())
	otherAddr2 := strings.ToLower(otherKey().Hex())
	entries += "unused=" + strings.ToLower(f.ownerAddr.Hex())
	resolver, err := appauth.NewStaticResolver(entries)
	if err != nil {
		t.Fatal(err)
	}
	f.br.Resolver = resolver
	f.br.SetGranteeApps(names)
	now := f.br.Now().Unix()
	put := func(owner, app string, actions []string, until int64) {
		if err := f.store.PutGrant(context.Background(), Grant{Owner: owner, Grantee: m.addrs[app], AppID: app, Actions: actions, ValidUntil: until, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	put(f.addr, "app-granted", []string{"create", "start", "stop", "delete"}, now+86400)
	put(f.addr, "app-ended", []string{"create", "start"}, now-100)
	put(f.addr, "app-revoked", []string{"create"}, now+86400)
	if _, err := f.store.DeleteGrant(context.Background(), f.addr, m.addrs["app-revoked"]); err != nil {
		t.Fatal(err)
	}
	put(f.addr, "app-other", []string{"stop"}, now+86400)
	put(otherAddr2, "app-otherkey", []string{"create"}, now+86400)
	f.accounts.lookupHook = func(a string) (Key, error) {
		if k, ok := f.accounts.keys[strings.ToLower(a)]; ok {
			return k, nil
		}
		return Key{}, ErrKeyUnknown
	}
	f.accounts.verdicts["acc-2/pr-2/"+otherAddr2] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-2", LeftMicros: left(1_000_000_000)}}}
	m.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		m.calls.Add(1)
		switch {
		case method == http.MethodPost && path == "/api/sandbox":
			m.creates.Add(1)
			return http.StatusOK, []byte(fmt.Sprintf(`{"id":"sbx-m-%d","provider_app_id":"prov-1","state":"started","desiredState":"running","cpu":2,"memory":4,"disk":10}`, m.creates.Load())), nil
		case method == http.MethodGet && path == "/api/sandbox":
			return http.StatusOK, []byte(`[]`), nil
		case method == http.MethodDelete:
			return http.StatusOK, []byte(`{}`), nil
		case method == http.MethodGet:
			return http.StatusOK, []byte(`{"id":"sbx-m-x","state":"stopped","desiredState":"running"}`), nil
		default:
			return http.StatusOK, []byte(`{"id":"sbx-m-x","state":"stopped","desiredState":"running"}`), nil
		}
	})
	return m
}

func b11Authed(t *testing.T, f *userFixture, method, path string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	return b11Call(t, f, method, path, body, f.signUserReq(t, method, path, body, f.key))
}

func b11AssertError(t *testing.T, code int, hdr http.Header, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	if code != wantStatus {
		t.Fatalf("status = %d body %s, want %d", code, body, wantStatus)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("error body is not JSON: %q", body)
	}
	if parsed["error"] != wantCode {
		t.Fatalf("error body = %s, want error %s", body, wantCode)
	}
	if ct := hdr.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json (%s)", ct, body)
	}
}

func b11BareRoutes(t *testing.T) []struct{ method, path string } {
	return []struct{ method, path string }{
		{http.MethodGet, "/api/sandbox"},
		{http.MethodPost, "/api/sandbox"},
		{http.MethodGet, "/api/sandbox/sbx-none"},
		{http.MethodPost, "/api/sandbox/sbx-none/start"},
		{http.MethodDelete, "/api/sandbox/sbx-none"},
	}
}

var gMatrixKinds = []string{"self", "app-granted", "app-ended", "app-revoked", "app-other", "app-otherkey", "app-second", "stranger"}

func TestB11ABadSignatureIsUnauthorizedEverywhere(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	otherKey, _ := crypto.GenerateKey()
	for _, route := range b11BareRoutes(t) {
		body := []byte{}
		hdr := f.signUserReq(t, route.method, route.path, body, otherKey)
		hdr["X-Wallet-Address"] = strings.ToLower(crypto.PubkeyToAddress(f.key.PublicKey).Hex())
		code, rhdr, resp := b11Call(t, f, route.method, route.path, body, hdr)
		b11AssertError(t, code, rhdr, resp, http.StatusUnauthorized, "unauthorized")
	}
}

func TestB11AnOversizedBodyIsTooLargeEverywhere(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	big := []byte(strings.Repeat("x", 300000))
	for _, route := range b11BareRoutes(t) {
		code, hdr, body := b11Authed(t, f, route.method, route.path, big)
		b11AssertError(t, code, hdr, body, http.StatusRequestEntityTooLarge, "too_large")
	}
}

func TestB11AnUnknownSandboxIsNotFoundAndTheServicesSaySo(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	for _, route := range b11BareRoutes(t)[2:] {
		code, hdr, body := b11Authed(t, f, route.method, route.path, nil)
		b11AssertError(t, code, hdr, body, http.StatusNotFound, "not_found")
	}
}

func TestB11AnErrorNullInASuccessSkipsTheOverlay(t *testing.T) {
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
		return http.StatusOK, []byte(`{"id":"` + sbx + `","state":"started","error":null}`), nil
	}
	f.br.ProviderGateway = gw
	code, _, body := b11Authed(t, f, http.MethodGet, "/api/sandbox/"+sbx, nil)
	if code != http.StatusOK {
		t.Fatalf("success with error null: %d %s", code, body)
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if _, has := parsed["error"]; has {
		t.Fatalf("error null in a success must skip the overlay: %s", body)
	}
	if parsed["id"] != sbx || parsed["state"] != "started" {
		t.Fatalf("success fields lost: %s", body)
	}
}

func TestB11AMangledBodyOnAUserRouteIsBadRequest(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, hdr, body := b11Authed(t, f, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":`))
	b11AssertError(t, code, hdr, body, http.StatusBadRequest, "bad_request")
}

func TestALongReadingIsNotReadBeforeASignature(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	if _, err := w.store.exec(context.Background(), `UPDATE listings SET running_code='not json'`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.store.GetListing(context.Background(), "prov-1"); err == nil {
		t.Fatal("the reading is not read at all")
	}
	window := w.now.Load()/60*60 - 120
	if status, body := w.report(t, "prov-1", fmt.Sprintf(`{"window_start":%d,"window_end":%d,"items":[]}`, window, window+60)); status != http.StatusOK {
		t.Errorf("a usage report: %d %s", status, body)
	}
	for _, path := range []string{"/v1/checkin", "/v1/usage"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"url":"https://prov-1.example"}`))
		req.Header.Set("X-App-Id", "prov-1")
		rec := httptest.NewRecorder()
		w.br.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a signature: %d", path, rec.Code)
		}
	}
	if _, err := w.br.ListPublicListings(context.Background()); err != nil {
		t.Errorf("the price list: %v", err)
	}
	snaps, err := w.store.AllProviderSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if all, _, _ := w.br.candidates(context.Background(), createRequest{Snapshot: "node-24"}, snaps); len(all) != 1 {
		t.Errorf("%d providers for a create", len(all))
	}
}

func (m *gMatrixFixture) sandboxBy(t *testing.T, app string) string {
	t.Helper()
	path := "/api/sandbox?on_behalf_of=" + m.addr
	body := createBody(m.userFixture, nil)
	var code int
	var answer []byte
	if app == "self" {
		code, answer = m.callAsSelf(t, http.MethodPost, "/api/sandbox", body)
	} else {
		hdr := g2Sign(t, m.userFixture, http.MethodPost, path, body, m.apps[app], "", nil)
		code, answer = g2Call(t, m.userFixture, http.MethodPost, path, body, hdr)
	}
	if code != http.StatusOK {
		t.Fatalf("the create of the sandbox for the column: %d %s", code, answer)
	}
	var resp map[string]any
	json.Unmarshal(answer, &resp)
	id, _ := resp["id"].(string)
	if id == "" {
		t.Fatalf("the create named no sandbox id: %s", answer)
	}
	return id
}

func (m *gMatrixFixture) lookups() int64 { return m.accounts.lookups.Load() }

func (m *gMatrixFixture) verdictCalls() int64 { return m.accounts.verdictCalls.Load() }

func (m *gMatrixFixture) callAsSelf(t *testing.T, method, path string, body []byte) (int, []byte) {
	t.Helper()
	hdr := m.signUserReq(t, method, path, body, m.key)
	return g2Call(t, m.userFixture, method, path, body, hdr)
}

func (m *gMatrixFixture) callAs(t *testing.T, method, path string, body []byte, app string) (int, []byte, string) {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	hdr := g2Sign(t, m.userFixture, method, path, body, m.apps[app], "", nil)
	code, resp := g2Call(t, m.userFixture, method, path, body, hdr)
	return code, resp, g2ErrorText(resp)
}

func TestGMatrixRouteStatusesForEveryCallerKind(t *testing.T) {
	m := newGMatrixFixture(t)
	body := createBody(m.userFixture, nil)
	onBehalf := "?on_behalf_of=" + m.addr
	createPath := "/api/sandbox" + onBehalf
	lookupsBefore := m.lookups()
	cells := map[string]map[string]int{
		"create":  {"self": 400, "app-granted": 200, "app-ended": 403, "app-revoked": 403, "app-other": 403, "app-otherkey": 403, "app-second": 403, "stranger": 403},
		"list":    {"self": 400, "app-granted": 200, "app-ended": 200, "app-revoked": 200, "app-other": 200, "app-otherkey": 200, "app-second": 200, "stranger": 200},
		"account": {"self": 400, "app-granted": 200, "app-ended": 403, "app-revoked": 403, "app-other": 200, "app-otherkey": 403, "app-second": 403, "stranger": 403},
	}
	for column, want := range cells {
		t.Run(column, func(t *testing.T) {
			for _, kind := range gMatrixKinds {
				path := map[string]string{"create": createPath, "list": "/api/sandbox" + onBehalf, "account": "/v1/account" + onBehalf}[column]
				method, body := http.MethodPost, body
				if column != "create" {
					method, body = http.MethodGet, nil
				}
				callsBefore := m.calls.Load()
				verdictsBefore := m.verdictCalls()
				var code int
				var resp []byte
				if kind == "self" {
					code, resp = m.callAsSelf(t, method, path, body)
				} else {
					code, resp, _ = m.callAs(t, method, path, body, kind)
				}
				if code != want[kind] {
					t.Fatalf("%s by %s: %d %s, want %d", column, kind, code, resp, want[kind])
				}
				if code >= 400 {
					if m.calls.Load() != callsBefore {
						t.Fatalf("%s by %s reached a provider though it was refused", column, kind)
					}
					if m.verdictCalls() != verdictsBefore {
						t.Fatalf("%s by %s asked for a verdict though it was refused", column, kind)
					}
				}
			}
		})
	}
	if m.lookups() == lookupsBefore {
		t.Fatal("no key was looked up at all")
	}

	sandboxColumns := []struct {
		name   string
		method string
		suffix string
		want   map[string]int
	}{
		{"get", http.MethodGet, "", map[string]int{"self": 200, "app-granted": 200, "app-ended": 404, "app-revoked": 403, "app-other": 404, "app-otherkey": 404, "app-second": 403, "stranger": 403}},
		{"start", http.MethodPost, "/start", map[string]int{"self": http.StatusConflict, "app-granted": 200, "app-ended": 404, "app-revoked": 403, "app-other": 404, "app-otherkey": 404, "app-second": 403, "stranger": 403}},
		{"stop", http.MethodPost, "/stop", map[string]int{"self": 200, "app-granted": 200, "app-ended": 404, "app-revoked": 403, "app-other": 404, "app-otherkey": 404, "app-second": 403, "stranger": 403}},
		{"archive", http.MethodPost, "/archive", map[string]int{"self": 200, "app-granted": 200, "app-ended": 404, "app-revoked": 403, "app-other": 404, "app-otherkey": 404, "app-second": 403, "stranger": 403}},
	}
	for _, column := range sandboxColumns {
		t.Run("sandbox/"+column.name, func(t *testing.T) {
			mc := newGMatrixFixture(t)
			sbx := mc.sandboxBy(t, "app-granted")
			for _, kind := range gMatrixKinds {
				path := "/api/sandbox/" + sbx + column.suffix
				callsBefore := mc.calls.Load()
				verdictsBefore := mc.verdictCalls()
				var code int
				var resp []byte
				if kind == "self" {
					code, resp = mc.callAsSelf(t, column.method, path, nil)
				} else {
					code, resp, _ = mc.callAs(t, column.method, path, nil, kind)
				}
				if code != column.want[kind] {
					t.Fatalf("%s by %s: %d %s, want %d", column.name, kind, code, resp, column.want[kind])
				}
				if code >= 400 {
					if mc.calls.Load() != callsBefore {
						t.Fatalf("%s by %s reached a provider though it was refused", column.name, kind)
					}
					if mc.verdictCalls() != verdictsBefore {
						t.Fatalf("%s by %s asked for a verdict though it was refused", column.name, kind)
					}
				}
			}
		})
	}
	t.Run("sandbox/delete", func(t *testing.T) {
		want := map[string]int{"self": 200, "app-granted": 200, "app-ended": 404, "app-revoked": 403, "app-other": 404, "app-otherkey": 404, "app-second": 403, "stranger": 403}
		for _, kind := range gMatrixKinds {
			mc := newGMatrixFixture(t)
			sbx := mc.sandboxBy(t, "app-granted")
			path := "/api/sandbox/" + sbx
			callsBefore := mc.calls.Load()
			verdictsBefore := mc.verdictCalls()
			var code int
			var resp []byte
			if kind == "self" {
				code, resp = mc.callAsSelf(t, http.MethodDelete, path, nil)
			} else {
				code, resp, _ = mc.callAs(t, http.MethodDelete, path, nil, kind)
			}
			if code != want[kind] {
				t.Fatalf("delete by %s: %d %s, want %d", kind, code, resp, want[kind])
			}
			if code >= 400 {
				if mc.calls.Load() != callsBefore {
					t.Fatalf("delete by %s reached a provider though it was refused", kind)
				}
				if mc.verdictCalls() != verdictsBefore {
					t.Fatalf("delete by %s asked for a verdict though it was refused", kind)
				}
			}
		}
	})
}

func TestOnlyNotFoundOfTappSaysTheAppIsNotVerified(t *testing.T) {
	for code, want := range map[codes.Code]bool{codes.NotFound: true, codes.Unavailable: false, codes.DeadlineExceeded: false, codes.Aborted: false, codes.DataLoss: false} {
		r := NewTeeResolver(16602, "0x1")
		r.resolve = func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
			return nil, fmt.Errorf("tee: ResolveAppIdentity: %w", status.Error(code, "x"))
		}
		_, _, _, err := r.Resolve(context.Background(), "prov-a")
		if err == nil || errors.Is(err, ErrAppNotVerified) != want {
			t.Errorf("%s: %v", code, err)
		}
	}
}

func TestAStartThatLosesToADeleteAnswersNotFound(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	n1OpenOrder(t, f, "order-1", "sbx-1", "pr-1", f.addr)
	f.br.Accounts = accountInterrupted{f.accounts, func() {
		if _, _, err := f.store.CloseOrderWithDelete(context.Background(), "order-1", "prov-1", "sbx-1", []byte(`{}`), f.br.Now().Unix()); err != nil {
			t.Error(err)
		}
	}}
	code, body := n1Call(t, f, f.key, http.MethodPost, "/api/sandbox/sbx-1/start", nil)
	if code != http.StatusNotFound {
		t.Fatalf("a start whose sandbox was deleted meanwhile: %d %s", code, body)
	}
	if f.prov1.starts.Load() != 0 {
		t.Fatal("the start of a deleted sandbox reached the provider")
	}
}

func TestR4ErrorBodiesAreTruncatedObjectsOnly(t *testing.T) {
	out, _, ok := parsedJSONBody(400, []byte(`{"error":"boom","secret":"keep"}`))
	if !ok {
		t.Fatal("an error body is an answer")
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("not json: %v", err)
	}
	if _, has := m["secret"]; has {
		t.Fatalf("a provider error body passed through fields other than error: %s", out)
	}
	if m["error"] != "boom" {
		t.Fatalf("error = %v, want boom", m["error"])
	}
	long := strings.Repeat("x", 400)
	out, _, ok = parsedJSONBody(400, []byte(`{"error":"`+long+`"}`))
	if !ok {
		t.Fatal("long error body not an answer")
	}
	m = map[string]any{}
	json.Unmarshal(out, &m)
	got, _ := m["error"].(string)
	if len(got) > 300 {
		t.Fatalf("error field of %d characters, want at most 300", len(got))
	}
}

func TestR7bActionAnswersOverlayTheOrderValues(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatal("no sandbox to act on")
	}
	orders, _ := f.store.ListOrdersByAccount(t.Context(), "acc-1")
	sbx := orders[0].SandboxID
	check := func(method, path string) map[string]any {
		t.Helper()
		c, body := f.call(t, method, path, nil, nil)
		if c != http.StatusOK {
			t.Fatalf("%s %s: code %d body %s", method, path, c, body)
		}
		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if got["id"] != sbx || got["cpu"] != float64(2) || got["memory"] != float64(4) || got["disk"] != float64(10) {
			t.Fatalf("%s %s: answer = %v, want the order's id and size", method, path, got)
		}
		return got
	}
	check(http.MethodGet, "/api/sandbox/"+sbx)
	check(http.MethodPost, "/api/sandbox/"+sbx+"/start")
	check(http.MethodPost, "/api/sandbox/"+sbx+"/stop")
}

func TestMixedHeaderSetsAnswer400OnBothRoutes(t *testing.T) {
	f := newUsageFixture(t)
	provKey, _ := crypto.GenerateKey()
	body := []byte(`{"window_start":1799999940,"window_end":1800000000,"items":[]}`)
	headers, err := appauth.SignWithNonce(provKey, "prov-1", "broker-1", http.MethodPost, "/v1/usage", body, nil, f.br.Now(), strings.Repeat("7", 32))
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, "/v1/usage", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("X-Wallet-Address", "0xabc")
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("usage route with both header sets: code %d", rec.Code)
	}

	uf := newUserFixture(t)
	uf.addListings()
	uf.br.ProviderGateway = NewGateway(uf.br.Key, uf.br.AppID, false)
	ub := createBody(uf, nil)
	uhdr := uf.signUserReq(t, http.MethodPost, "/api/sandbox", ub, uf.key)
	ureq, _ := http.NewRequest(http.MethodPost, "/api/sandbox", bytes.NewReader(ub))
	for k, v := range uhdr {
		ureq.Header.Set(k, v)
	}
	ureq.Header.Set("X-App-Id", "prov-1")
	urec := httptest.NewRecorder()
	uf.br.Handler().ServeHTTP(urec, ureq)
	if urec.Code != http.StatusBadRequest {
		t.Fatalf("user route with both header sets: code %d", urec.Code)
	}
}

func TestUserAndAppNoncesAreSeparateStores(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	appStore := NewAppNonceStore(store)
	userStore := NewUserNonceStore(store)
	until := time.Now().Add(5 * time.Minute)
	fresh, err := userStore.Use(context.Background(), "nonce-shared", until)
	if err != nil || !fresh {
		t.Fatalf("user nonce: %v %v", fresh, err)
	}
	fresh, err = appStore.Use(context.Background(), "nonce-shared", until)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh {
		t.Fatal("a user nonce blocked the same app nonce: the stores are shared")
	}
	fresh, err = appStore.Use(context.Background(), "nonce-shared", until)
	if fresh || err != nil {
		t.Fatalf("app nonce replay accepted: %v %v", fresh, err)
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
