package acctbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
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

func TestB11TheAccountServiceDownIsUnavailableOnEveryRoute(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.accounts.failFor.Store(1)
	for _, route := range b11BareRoutes(t) {
		code, hdr, body := b11Authed(t, f, route.method, route.path, nil)
		b11AssertError(t, code, hdr, body, http.StatusServiceUnavailable, "account_unavailable")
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
