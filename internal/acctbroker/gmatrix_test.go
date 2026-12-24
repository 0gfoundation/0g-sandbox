package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

type gMatrixFixture struct {
	*userFixture
	apps    map[string]*ecdsa.PrivateKey
	addrs   map[string]string
	calls   atomic.Int64
	creates atomic.Int64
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

var gMatrixKinds = []string{"self", "app-granted", "app-ended", "app-revoked", "app-other", "app-otherkey", "app-second", "stranger"}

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
