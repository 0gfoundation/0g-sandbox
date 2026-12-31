package acctbroker

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type enterBodyCounter struct {
	n atomic.Int64
	r io.Reader
}

func (c *enterBodyCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func enterDo(t *testing.T, f *userFixture, method, path string, body []byte, hdr map[string]string) (*httptest.ResponseRecorder, int64) {
	t.Helper()
	var rd io.Reader
	var counter *enterBodyCounter
	if body != nil {
		counter = &enterBodyCounter{r: bytes.NewReader(body)}
		rd = counter
	}
	req, err := http.NewRequest(method, "http://broker"+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if counter == nil {
		return rec, 0
	}
	return rec, counter.n.Load()
}

func enterCall(t *testing.T, f *userFixture, method, path string, body []byte, key *ecdsa.PrivateKey) (*httptest.ResponseRecorder, int64) {
	if body == nil {
		body = []byte{}
	}
	k := f.key
	if key != nil {
		k = key
	}
	return enterDo(t, f, method, path, body, f.signUserReq(t, method, path, body, k))
}

func enterSandboxAt(t *testing.T, f *userFixture, provider string) string {
	t.Helper()
	code, body := f.createSandboxAt(t, provider)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	var resp struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	return resp.ID
}

func enterCode(t *testing.T, body []byte) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("body not json: %s", body)
	}
	s, _ := m["error"].(string)
	return s
}

func enterHoldNothing(t *testing.T, read int64) {
	t.Helper()
	if read != 0 {
		t.Fatalf("the body was read: %d bytes", read)
	}
}

func TestEnterTheBodyIsHeldOnlyAfterSignatureKeyAndOrder(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	big := bytes.Repeat([]byte{'z'}, 64<<10)
	unknown, _ := crypto.GenerateKey()
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/api/sandbox/" + sbx + "/ssh-access"},
		{http.MethodPost, "/api/toolbox/" + sbx + "/x"},
	} {
		t.Run("wrong signature "+route.path, func(t *testing.T) {
			hdr := f.signUserReq(t, route.method, route.path, big, f.key)
			hdr["X-Wallet-Signature"] = strings.Repeat("0", len(hdr["X-Wallet-Signature"]))
			rec, read := enterDo(t, f, route.method, route.path, big, hdr)
			if rec.Code != http.StatusUnauthorized || enterCode(t, rec.Body.Bytes()) != "unauthorized" {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			enterHoldNothing(t, read)
		})
		t.Run("unknown key "+route.path, func(t *testing.T) {
			f.accounts.lookupHook = func(string) (Key, error) { return Key{}, ErrKeyUnknown }
			t.Cleanup(func() { f.accounts.lookupHook = nil })
			rec, read := enterDo(t, f, route.method, route.path, big,
				f.signUserReq(t, route.method, route.path, big, unknown))
			if rec.Code != http.StatusForbidden || enterCode(t, rec.Body.Bytes()) != "unknown_key" {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			enterHoldNothing(t, read)
		})
		t.Run("another account "+route.path, func(t *testing.T) {
			rec, read := enterDo(t, f, route.method, route.path, big,
				f.signUserReq(t, route.method, route.path, big, otherKeyPriv()))
			if rec.Code != http.StatusNotFound || enterCode(t, rec.Body.Bytes()) != "not_found" {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			enterHoldNothing(t, read)
		})
	}
	f.accounts.lookupHook = func(string) (Key, error) { return Key{}, ErrKeyUnknown }
	t.Cleanup(func() { f.accounts.lookupHook = nil })
	rec, read := enterDo(t, f, http.MethodPost, "/api/sandbox", big,
		f.signUserReq(t, http.MethodPost, "/api/sandbox", big, unknown))
	if rec.Code != http.StatusForbidden || enterCode(t, rec.Body.Bytes()) != "unknown_key" {
		t.Fatalf("create with an unknown key: %d %s", rec.Code, rec.Body.String())
	}
	enterHoldNothing(t, read)
	wrong, _ := crypto.GenerateKey()
	hdr := f.signUserReq(t, http.MethodPost, "/api/sandbox", big, wrong)
	hdr["X-Wallet-Signature"] = strings.Repeat("0", len(hdr["X-Wallet-Signature"]))
	rec, read = enterDo(t, f, http.MethodPost, "/api/sandbox", big, hdr)
	if rec.Code != http.StatusUnauthorized || enterCode(t, rec.Body.Bytes()) != "unauthorized" {
		t.Fatalf("create with a wrong signature: %d %s", rec.Code, rec.Body.String())
	}
	enterHoldNothing(t, read)
}

func TestEnterUnusableKeyKeepsTheBodyUnread(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	bad, _ := crypto.GenerateKey()
	addr := strings.ToLower(crypto.PubkeyToAddress(bad.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: addr, Products: []string{"billing"}}
	path := "/api/sandbox/" + sbx + "/ssh-access"
	rec, read := enterCall(t, f, http.MethodPost, path, []byte(`{}`), bad)
	if rec.Code != http.StatusForbidden || enterCode(t, rec.Body.Bytes()) != "key_not_usable" {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	enterHoldNothing(t, read)
}

func TestEnterAPlacingOrderIsNotFoundOnSshAccess(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	now := f.br.Now().Unix()
	order := &Order{ID: "ord-place", ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1",
		KeyID: strings.ToLower(f.addr), CPU: 2, MemGB: 4, DiskGB: 10, Rate: b9Rate100(),
		State: OrderPlacing, CreatedAt: now, UpdatedAt: now}
	if err := f.store.PlaceOrder(t.Context(), order, now+600, now, []byte(`{}`), []byte(`{}`), KeyState{}); err != nil {
		t.Fatal(err)
	}
	path := "/api/sandbox/ord-place/ssh-access"
	rec, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
	if rec != http.StatusNotFound {
		t.Fatalf("a placing order answers ssh-access with %d %s", rec, body)
	}
}

func TestEnterASandboxOfAClosedOrderRefusesSsh(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	code, body := f.call(t, http.MethodDelete, "/api/sandbox/"+sbx, nil,
		f.signUserReq(t, http.MethodDelete, "/api/sandbox/"+sbx, nil, f.key))
	if code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, body)
	}
	path := "/api/sandbox/" + sbx + "/ssh-access"
	rec, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
	if rec != http.StatusNotFound {
		t.Fatalf("a deleted sandbox answers ssh-access with %d %s", rec, body)
	}
}

func TestEnterSSHDefaultAnswer(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	path := "/api/sandbox/" + sbx + "/ssh-access"
	code, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
	if code != http.StatusOK {
		t.Fatalf("status %d body %s", code, body)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	if m["token"] != "tok-default" || m["sshCommand"] != "ssh tok-default@host-1.example.com" {
		t.Fatalf("answer %v", m)
	}
}

func TestEnterAnyUsableKeyOfTheAccountAndNoPayerMove(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	mate, _ := crypto.GenerateKey()
	mateAddr := strings.ToLower(crypto.PubkeyToAddress(mate.PublicKey).Hex())
	f.accounts.keys[mateAddr] = Key{AccountID: "acc-1", PrincipalID: "pr-mate", KeyID: mateAddr, Products: []string{"sandbox"}}
	path := "/api/sandbox/" + sbx + "/ssh-access"
	code, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, mate))
	if code != http.StatusOK {
		t.Fatalf("a usable key of the account cannot enter: %d %s", code, body)
	}
	orders, err := f.store.ListOrdersByAccount(t.Context(), "acc-1")
	if err != nil || len(orders) != 1 {
		t.Fatal(err, len(orders))
	}
	if orders[0].PrincipalID != "pr-1" || orders[0].KeyID != strings.ToLower(f.addr) {
		t.Fatalf("entering moved the payer: %+v", orders[0])
	}
}

func TestEnterHostileSSHCommandsAreRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	long := strings.Repeat("a", 257)
	hostile := []string{
		"telnet host.example.com",
		"ssh -o ProxyCommand=evil tok@host.example.com",
		"ssh tok@host.example.com other@host2.example.com",
		"ssh tok@host.example.com\nrm -rf /",
		"ssh $(whoami)@host.example.com",
		"ssh -tok@host.example.com",
		"ssh tok@-host.example.com",
		"",
		"ssh  tok@host.example.com",
		"ssh -p 0 tok@host.example.com",
		"ssh -p 65536 tok@host.example.com",
		"ssh -p abc tok@host.example.com",
		"ssh -p 22 -p 23 tok@host.example.com",
		"ssh -p22 tok@host.example.com",
		"ssh tok extra@host.example.com",
		"ssh " + long + "@host.example.com",
		"ssh tok@host_bad.example.com",
		"ssh tok@",
		"ssh @host.example.com",
		"ssh -p 22",
		"ssh",
		`ssh 'tok'@host.example.com`,
		"ssh -p 99999 tok@host.example.com",
	}
	for _, cmd := range hostile {
		t.Run(cmd, func(t *testing.T) {
			f.prov1.sshAnswers.Store([]byte(`{"token":"tok","expiresAt":"2030-01-01T00:00:00Z","sshCommand":` + jsonString(cmd) + `}`))
			path := "/api/sandbox/" + sbx + "/ssh-access"
			code, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
			if code != http.StatusBadGateway || enterCode(t, body) != "provider_answer_invalid" {
				t.Fatalf("sshCommand %q answers %d %s", cmd, code, body)
			}
		})
	}
}

func TestEnterTheAnswerIsBuiltAnewFromParts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	rows := []struct{ command, want string }{
		{"ssh tok@host.example.com", "ssh tok@host.example.com"},
		{"ssh -p 2222 tok@host.example.com", "ssh -p 2222 tok@host.example.com"},
		{"ssh tok@host.example.com -p 2222", "ssh -p 2222 tok@host.example.com"},
		{"ssh tok@host", "ssh tok@host"},
		{"ssh -p 2222 tok@localhost", "ssh -p 2222 tok@127.0.0.1"},
	}
	for _, row := range rows {
		t.Run(row.command, func(t *testing.T) {
			f.prov1.sshAnswers.Store([]byte(`{"token":"tok","expiresAt":"2030-01-01T00:00:00Z","sshCommand":` + jsonString(row.command) + `}`))
			path := "/api/sandbox/" + sbx + "/ssh-access"
			code, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
			if code != http.StatusOK {
				t.Fatalf("status %d body %s", code, body)
			}
			var m map[string]any
			if err := json.Unmarshal(body, &m); err != nil {
				t.Fatal(err)
			}
			if m["sshCommand"] != row.want || m["token"] != "tok" || m["expiresAt"] != "2030-01-01T00:00:00Z" {
				t.Fatalf("answer %v", m)
			}
		})
	}
}

func TestEnterNoAnswerThatIsNotJSONIsPassedOn(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	f.prov1.sshAnswers.Store([]byte("?"))
	path := "/api/sandbox/" + sbx + "/ssh-access"
	code, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
	if code != http.StatusBadGateway || enterCode(t, body) != "provider_answer_invalid" {
		t.Fatalf("status %d body %s", code, body)
	}
}

func TestEnterAProviderOfTheBrokerRefusesAndVanishes(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	path := "/api/sandbox/" + sbx + "/ssh-access"
	f.prov1.sshAnswers.Store([]byte("!"))
	code, body := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
	if code != http.StatusBadGateway || enterCode(t, body) != "provider_unreachable" {
		t.Fatalf("a provider's 401 answers %d %s", code, body)
	}
	f.srv1.Close()
	code, _ = f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
	if code != http.StatusBadGateway {
		t.Fatalf("a vanished provider answers %d", code)
	}
}

func TestEnterTheLogHoldsNoToken(t *testing.T) {
	observed, logs := observer.New(zap.InfoLevel)
	restore := zap.ReplaceGlobals(zap.New(observed))
	defer restore()
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	sbx := enterSandboxAt(t, f, "prov-1")
	path := "/api/sandbox/" + sbx + "/ssh-access"
	code, _ := f.call(t, http.MethodPost, path, nil, f.signUserReq(t, http.MethodPost, path, nil, f.key))
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	for _, line := range logs.All() {
		text := line.Message + " " + enterFieldText(line.Context)
		if strings.Contains(text, "tok-default") || strings.Contains(text, "sshCommand") {
			t.Fatalf("the log names the token or the command: %s", text)
		}
		if strings.Contains(text, "/api/toolbox/") || strings.Contains(text, "ssh-access/") {
			t.Fatalf("the log names the route body: %s", text)
		}
	}
}

func enterFieldText(fields []zapcore.Field) string {
	var b strings.Builder
	for _, f := range fields {
		fmt.Fprintf(&b, "%s=%v ", f.String, f.Interface)
	}
	return b.String()
}

func jsonString(s string) string {
	raw, _ := json.Marshal(s)
	return string(raw)
}
