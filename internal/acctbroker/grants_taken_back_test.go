package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

// lateBody runs before at its first read: the body of a client that takes its time.
type lateBody struct {
	before func()
	rest   io.Reader
	read   int
}

func (l *lateBody) Read(p []byte) (int, error) {
	if before := l.before; before != nil {
		l.before = nil
		before()
	}
	n, err := l.rest.Read(p)
	l.read += n
	return n, err
}

func (l *lateBody) Close() error { return nil }

func lateCall(t *testing.T, f *userFixture, method, path string, body []byte, key *ecdsa.PrivateKey, before func()) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, "http://broker"+path, &lateBody{before: before, rest: bytes.NewReader(body)})
	for name, value := range g2Sign(t, f, method, path, body, key, "", nil) {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// signRaw signs a message as it is written, not as Go would write it.
func signRaw(t *testing.T, key *ecdsa.PrivateKey, message string) map[string]string {
	t.Helper()
	sig, err := crypto.Sign(appauth.HashMessage([]byte(message)), key)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"X-Wallet-Address":   strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()),
		"X-Signed-Message":   base64.StdEncoding.EncodeToString([]byte(message)),
		"X-Wallet-Signature": hex.EncodeToString(sig),
	}
}

func takeBack(t *testing.T, f *userFixture, app string) string {
	t.Helper()
	path := "/api/grants/" + app
	code, body := g2Call(t, f, http.MethodDelete, path, nil, g2Sign(t, f, http.MethodDelete, path, nil, f.key, app, nil))
	if code != http.StatusOK {
		t.Fatalf("the revocation: %d %s", code, body)
	}
	return string(body)
}

func allow(t *testing.T, f *userFixture, app string, validUntil int64, actions ...string) (int, string) {
	t.Helper()
	body := g2GrantBody(actions, validUntil)
	code, answer := g2Call(t, f, http.MethodPost, "/api/grants", body, g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, app, json.RawMessage(body)))
	return code, string(answer)
}

func liveGrants(t *testing.T, f *userFixture) []Grant {
	t.Helper()
	code, body := g2Call(t, f, http.MethodGet, "/api/grants", nil, g2Sign(t, f, http.MethodGet, "/api/grants", nil, f.key, "", nil))
	var listed struct {
		Grants []Grant `json:"grants"`
	}
	if err := json.Unmarshal(body, &listed); code != http.StatusOK || err != nil {
		t.Fatalf("the list of the grants: %d %s", code, body)
	}
	return listed.Grants
}

func wantRefusal(t *testing.T, what string, code int, body []byte, wantCode int, words ...string) {
	t.Helper()
	for _, word := range words {
		if !strings.Contains(string(body), word) {
			t.Fatalf("%s: %d %s, want %q in it", what, code, body, word)
		}
	}
	if code != wantCode {
		t.Fatalf("%s: %d %s, want %d", what, code, body, wantCode)
	}
}

// A create reads the grant when its headers arrive. What was decided until the
// order is written counts as well.
func TestACreateOfAnAppNeedsItsGrantUntilTheOrderIsWritten(t *testing.T) {
	for name, meanwhile := range map[string]func(*testing.T, *userFixture, string){
		"taken back": func(t *testing.T, f *userFixture, app string) { takeBack(t, f, app) },
		"narrowed": func(t *testing.T, f *userFixture, app string) {
			if code, body := allow(t, f, app, g2Future(), "start", "stop"); code != http.StatusOK {
				t.Fatalf("the narrower grant: %d %s", code, body)
			}
		},
		"ended": func(t *testing.T, f *userFixture, app string) {
			soon := f.br.Now().Unix() + 30
			if code, body := allow(t, f, app, soon, "create"); code != http.StatusOK {
				t.Fatalf("the shorter grant: %d %s", code, body)
			}
			f.br.Now = func() time.Time { return time.Unix(soon, 0) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, appKey, app := g3GranteeFixture(t, "create")
			path := "/api/sandbox?on_behalf_of=" + f.addr
			code, body := lateCall(t, f, http.MethodPost, path, createBody(f, nil), appKey, func() { meanwhile(t, f, app) })
			wantRefusal(t, "a create whose grant is "+name+" while its body comes in", code, body, http.StatusForbidden, `"no_grant"`, `"action":"create"`)
			if orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1"); err != nil || len(orders) != 0 {
				t.Fatalf("%d orders written, %v", len(orders), err)
			}
			if n := f.prov1.creates.Load(); n != 0 {
				t.Fatalf("%d creates sent to the provider", n)
			}
		})
	}
}

func TestASecondProviderGetsNoOrderAfterTheGrantIsTakenBack(t *testing.T) {
	f, appKey, app := g3GranteeFixture(t, "create")
	var asked []string
	f.br.ProviderGateway = forwardFunc(func(_ context.Context, l *Listing, method, path string, _, _ []byte) (int, []byte, error) {
		if method != http.MethodPost || path != "/api/sandbox" {
			return http.StatusOK, []byte(`{}`), nil
		}
		asked = append(asked, l.AppID)
		if len(asked) == 1 {
			takeBack(t, f, app)
			return http.StatusServiceUnavailable, []byte(`{"error":"no capacity"}`), nil
		}
		return http.StatusOK, []byte(`{"id":"sbx-after","state":"started","cpu":2,"memory":4,"disk":10}`), nil
	})
	code, body, _ := g3GranteeCreate(t, f, appKey, nil)
	wantRefusal(t, "the create", code, body, http.StatusForbidden, `"no_grant"`)
	if len(asked) != 1 {
		t.Fatalf("asked %v after the revocation was answered", asked)
	}
	if orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen, OrderPlacing); len(orders) != 0 {
		t.Fatalf("orders left: %+v", orders)
	}
}

func TestAStartOfAnAppNeedsItsGrantUntilItIsWritten(t *testing.T) {
	f, appKey, app := g3GranteeFixture(t, "create", "start")
	sbx := g4GranteeCreate(t, f, appKey)
	path := "/api/sandbox/" + sbx + "/start"
	before, err := f.store.FindOrderByOrderer(context.Background(), app, sbx)
	if err != nil {
		t.Fatal(err)
	}
	starts := f.prov1.starts.Load()
	code, body := lateCall(t, f, http.MethodPost, path, []byte("{}"), appKey, func() {
		takeBack(t, f, app)
		if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusOK {
			t.Fatalf("the user's stop: %d %s", code, body)
		}
	})
	wantRefusal(t, "a start after the revocation and the user's stop", code, body, http.StatusForbidden, `"no_grant"`, `"action":"start"`)
	if n := f.prov1.starts.Load(); n != starts {
		t.Fatalf("%d starts sent to the provider", n-starts)
	}
	after, err := f.store.FindOrderByOrderer(context.Background(), app, sbx)
	if err != nil || after.StartedAt != before.StartedAt || after.KeyID != before.KeyID {
		t.Fatalf("the refused start changed the order: %+v, before %+v, %v", after, before, err)
	}
	// The key that pays cannot start what the app ordered.
	if code, body := f.call(t, http.MethodPost, path, []byte("{}"), nil); code != http.StatusConflict || !strings.Contains(string(body), "ordered_by_app") {
		t.Fatalf("the user's own start: %d %s", code, body)
	}
}

// A grant request waits for the account service and the registry. What its key
// decided meanwhile stays.
func TestASlowGrantDoesNotUndoWhatCameLater(t *testing.T) {
	slowGrant := func(t *testing.T, meanwhile func(f *userFixture, app string)) (*userFixture, string, int, string) {
		f, _, app := g2GranteeFixture(t)
		real, once := f.accounts.keys[f.addr], false
		f.accounts.lookupHook = func(address string) (Key, error) {
			if address == f.addr && !once {
				once = true
				meanwhile(f, app)
			}
			return real, nil
		}
		code, body := allow(t, f, app, g2Future()+86400, "create", "start", "stop", "delete")
		return f, app, code, body
	}
	t.Run("a revocation, though there was nothing to take back yet", func(t *testing.T) {
		f, _, code, body := slowGrant(t, func(f *userFixture, app string) {
			if answer := takeBack(t, f, app); !strings.Contains(answer, `"revoked":false`) {
				t.Fatalf("the revocation: %s", answer)
			}
		})
		wantRefusal(t, "the older grant", code, []byte(body), http.StatusConflict, `"superseded"`)
		if left := liveGrants(t, f); len(left) != 0 {
			t.Fatalf("live after the revocation: %+v", left)
		}
	})
	t.Run("a narrower grant", func(t *testing.T) {
		f, _, code, body := slowGrant(t, func(f *userFixture, app string) {
			if code, body := allow(t, f, app, g2Future(), "stop"); code != http.StatusOK {
				t.Fatalf("the newer grant: %d %s", code, body)
			}
		})
		wantRefusal(t, "the older grant", code, []byte(body), http.StatusConflict, `"superseded"`)
		if left := liveGrants(t, f); len(left) != 1 || !slices.Equal(left[0].Actions, []string{"stop"}) {
			t.Fatalf("live: %+v", left)
		}
	})
	t.Run("nothing that concerns it", func(t *testing.T) {
		f, app, code, body := slowGrant(t, func(f *userFixture, _ string) { takeBack(t, f, "0x"+strings.Repeat("22", 20)) })
		if code != http.StatusOK {
			t.Fatalf("a grant while another one is taken back: %d %s", code, body)
		}
		if code, body := allow(t, f, app, g2Future(), "stop"); code != http.StatusOK {
			t.Fatalf("a grant after it: %d %s", code, body)
		}
		if left := liveGrants(t, f); len(left) != 1 || !slices.Equal(left[0].Actions, []string{"stop"}) {
			t.Fatalf("live: %+v", left)
		}
		if n := len(f.br.grantRequests.open); n != 0 {
			t.Fatalf("%d finished requests are still remembered", n)
		}
	})
	t.Run("a revocation that could not be written", func(t *testing.T) {
		f, _, code, body := slowGrant(t, func(f *userFixture, app string) {
			f.br.Store = undeletable{f.br.Store}
			path := "/api/grants/" + app
			code, body := g2Call(t, f, http.MethodDelete, path, nil, g2Sign(t, f, http.MethodDelete, path, nil, f.key, app, nil))
			wantRefusal(t, "the revocation", code, body, http.StatusInternalServerError)
		})
		if left := liveGrants(t, f); code != http.StatusOK || len(left) != 1 {
			t.Fatalf("the grant: %d %s, live %+v", code, body, left)
		}
	})
}

// lateNonce holds the first nonce back while meanwhile runs.
type lateNonce struct {
	appauth.NonceStore
	meanwhile func()
}

func (l *lateNonce) Use(ctx context.Context, nonce string, until time.Time) (bool, error) {
	if meanwhile := l.meanwhile; meanwhile != nil {
		l.meanwhile = nil
		meanwhile()
	}
	return l.NonceStore.Use(ctx, nonce, until)
}

func TestAGrantThatWaitsForItsNonceDoesNotUndoWhatCameLater(t *testing.T) {
	for name, tc := range map[string]struct {
		later func(t *testing.T, f *userFixture, app string)
		left  []string
	}{
		"a revocation": {func(t *testing.T, f *userFixture, app string) { takeBack(t, f, app) }, nil},
		"a narrower grant": {func(t *testing.T, f *userFixture, app string) {
			if code, body := allow(t, f, app, g2Future(), "stop"); code != http.StatusOK {
				t.Fatalf("the newer grant: %d %s", code, body)
			}
		}, []string{"stop"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, app := g2GranteeFixture(t)
			f.br.userNonces = &lateNonce{f.br.userNonces, func() { tc.later(t, f, app) }}
			code, body := allow(t, f, app, g2Future(), "create", "start")
			wantRefusal(t, "the older grant", code, []byte(body), http.StatusConflict, `"superseded"`)
			var left []string
			for _, g := range liveGrants(t, f) {
				left = append(left, g.Actions...)
			}
			if !slices.Equal(left, tc.left) {
				t.Fatalf("allowed now: %v, want %v", left, tc.left)
			}
			if n := len(f.br.grantRequests.open); n != 0 {
				t.Fatalf("%d finished requests are still remembered", n)
			}
		})
	}
}

// A message that is sent again takes a turn too, but decides nothing.
func TestAGrantSentAgainOvertakesNobody(t *testing.T) {
	f, _, app := g2GranteeFixture(t)
	body := g2GrantBody([]string{"stop"}, g2Future())
	headers := g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, app, json.RawMessage(body))
	if code, answer := g2Call(t, f, http.MethodPost, "/api/grants", body, headers); code != http.StatusOK {
		t.Fatalf("%d %s", code, answer)
	}
	f.br.userNonces = &lateNonce{f.br.userNonces, func() {
		code, answer := g2Call(t, f, http.MethodPost, "/api/grants", body, headers)
		wantRefusal(t, "the same message again", code, answer, http.StatusUnauthorized)
	}}
	if code, answer := allow(t, f, app, g2Future(), "create", "start"); code != http.StatusOK {
		t.Fatalf("the grant it met: %d %s", code, answer)
	}
}

type undeletable struct{ Store }

func (undeletable) DeleteGrant(context.Context, string, string) (bool, error) {
	return false, errors.New("disk I/O error")
}

// Provider one leaves a create unanswered. When it answers at last, it names the
// sandbox that runs at provider two by now.
func TestAnAbandonedOrderHidesNoRunningSandboxFromItsApp(t *testing.T) {
	f, appKey, app := g3GranteeFixture(t, "create", "start", "stop", "delete")
	asked, answer := make(chan struct{}), make(chan struct{})
	var stops, deletes []string
	f.br.ProviderGateway = forwardFunc(func(_ context.Context, l *Listing, method, path string, _, _ []byte) (int, []byte, error) {
		shared := []byte(`{"id":"sbx-shared","state":"started","cpu":2,"memory":4,"disk":10}`)
		switch {
		case method == http.MethodPost && path == "/api/sandbox" && l.AppID == "prov-1":
			close(asked)
			<-answer
		case method == http.MethodPost && strings.HasSuffix(path, "/stop"):
			stops = append(stops, l.AppID)
		case method == http.MethodDelete:
			deletes = append(deletes, l.AppID)
		}
		return http.StatusOK, shared, nil
	})
	first := make(chan int, 1)
	at := func(provider string) []byte {
		return createBody(f, func(b map[string]any) { b["provider_app_id"] = provider })
	}
	go func() {
		code, _, _ := g3GranteeCreate(t, f, appKey, at("prov-1"))
		first <- code
	}()
	<-asked
	if code, body, _ := g3GranteeCreate(t, f, appKey, at("prov-2")); code != http.StatusOK {
		t.Fatalf("the create at provider two: %d %s", code, body)
	}
	close(answer)
	if code := <-first; code != http.StatusBadGateway {
		t.Fatalf("the create that provider one answered with a taken id: %d", code)
	}

	call := func(method, path string) (int, []byte) {
		return g2Call(t, f, method, path, nil, g2Sign(t, f, method, path, nil, appKey, "", nil))
	}
	if code, body := call(http.MethodGet, "/api/sandbox/sbx-shared"); code != http.StatusOK {
		t.Fatalf("the running sandbox is gone to its app: %d %s", code, body)
	}
	if code, body := call(http.MethodPost, "/api/sandbox/sbx-shared/stop"); code != http.StatusOK || !slices.Equal(stops, []string{"prov-2"}) {
		t.Fatalf("the stop: %d %s, sent to %v", code, body, stops)
	}
	// What provider one says it made is still deleted there, and only there.
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(deletes, []string{"prov-1"}) {
		t.Fatalf("deletes sent to %v", deletes)
	}
	if o, err := f.store.FindOrderByOrderer(context.Background(), app, "sbx-shared"); err != nil || o.State != OrderOpen {
		t.Fatalf("the app's order: %+v, %v", o, err)
	}
}

func TestAnAbandonedOrderIsFoundLast(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	for i, o := range []*Order{
		openOrder("ord-old", "prov-1", "sbx-1", "acc-1", "pr-1", "0xkey"),
		openOrder("ord-now", "prov-2", "sbx-1", "acc-1", "pr-1", "0xkey"),
		openOrder("ord-new", "prov-3", "sbx-1", "acc-1", "pr-1", "0xkey"),
	} {
		o.OrderedBy, o.OrderedByApp, o.ForKey, o.CreatedAt = "0xapp", "attestor", "0xkey", int64(1000+i)
		if err := s.CreateOrder(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	for _, turn := range []struct {
		id    string
		state OrderState
	}{{"ord-old", OrderAbandoned}, {"ord-new", OrderAbandoned}, {"ord-now", OrderClosed}} {
		if _, err := s.db.Exec(`UPDATE orders SET state=? WHERE id=?`, string(turn.state), turn.id); err != nil {
			t.Fatal(err)
		}
		if turn.id == "ord-old" {
			continue // the third is open as well
		}
		if o, err := s.FindOrderByOrderer(ctx, "0xapp", "sbx-1"); err != nil || o.ID != "ord-now" {
			t.Fatalf("after %s is %s: found %+v, %v", turn.id, turn.state, o, err)
		}
	}
}

// An app that the broker no longer names has no say in what it ordered.
func TestAnAppTakenOffTheListHasNoSayInWhatItOrdered(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start", "stop", "delete")
	sbx := g4GranteeCreate(t, f, appKey)
	f.br.SetGranteeApps([]string{"another-app"})
	var sent []string
	real := f.br.ProviderGateway
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, body, payload []byte) (int, []byte, error) {
		sent = append(sent, method+" "+path)
		return real.Forward(ctx, l, method, path, body, payload)
	})
	for _, call := range []struct{ method, path string }{
		{http.MethodGet, "/api/sandbox/" + sbx},
		{http.MethodPost, "/api/sandbox/" + sbx + "/start"},
		{http.MethodPost, "/api/sandbox/" + sbx + "/stop"},
		{http.MethodPost, "/api/sandbox/" + sbx + "/archive"},
		{http.MethodDelete, "/api/sandbox/" + sbx},
		{http.MethodGet, "/api/sandbox?on_behalf_of=" + f.addr},
		{http.MethodPost, "/api/sandbox?on_behalf_of=" + f.addr},
		{http.MethodGet, "/v1/account?on_behalf_of=" + f.addr},
	} {
		code, body := g2Call(t, f, call.method, call.path, nil, g2Sign(t, f, call.method, call.path, nil, appKey, "", nil))
		wantRefusal(t, call.method+" "+call.path, code, body, http.StatusForbidden, `"grantee_not_allowed"`)
	}
	if len(sent) != 0 {
		t.Fatalf("sent to the provider: %v", sent)
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("the user's own stop: %d %s", code, body)
	}
}

// Where the key has nothing to put right, no answer asks it for a permission:
// it would sign one after the other in vain.
func TestAGrantIsAskedForOnlyWhereOneIsMissing(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	app := strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex())
	ask := func(method, path string) string {
		t.Helper()
		code, body := g2Call(t, f, method, path, nil, g2Sign(t, f, method, path, nil, appKey, "", nil))
		if code != http.StatusForbidden {
			t.Fatalf("%s %s: %d %s", method, path, code, body)
		}
		return g2ErrorText(body)
	}
	create, account := "/api/sandbox?on_behalf_of="+f.addr, "/v1/account?on_behalf_of="+f.addr
	put := func(until int64, actions ...string) {
		t.Helper()
		grant := Grant{Owner: f.addr, Grantee: app, AppID: "attestor", Actions: actions, ValidUntil: until, CreatedAt: 1}
		if err := f.store.PutGrant(context.Background(), grant); err != nil {
			t.Fatal(err)
		}
	}
	for _, turn := range []struct {
		name    string
		apps    []string
		grant   func()
		create  string
		account string
	}{
		{"it has ended", []string{"attestor"}, func() { put(f.br.Now().Unix(), "create") }, "no_grant", "no_grant"},
		{"it has ended and the app is off the list", nil, func() {}, "grantee_not_allowed", "grantee_not_allowed"},
		{"it names something else and the app is off the list", nil, func() { put(g2Future(), "stop") }, "grantee_not_allowed", "grantee_not_allowed"},
		{"there is none", []string{"attestor"}, func() {
			if _, err := f.store.DeleteGrant(context.Background(), f.addr, app); err != nil {
				t.Fatal(err)
			}
		}, "no_grant", "no_grant"},
	} {
		f.br.SetGranteeApps(turn.apps)
		turn.grant()
		if got := ask(http.MethodPost, create); got != turn.create {
			t.Errorf("%s: a create is refused with %q", turn.name, got)
		}
		if got := ask(http.MethodGet, account); got != turn.account {
			t.Errorf("%s: the account's question is refused with %q", turn.name, got)
		}
	}
}

// Nobody whom the broker does not know makes it hold a body.
func TestAStrangersListHoldsNoBody(t *testing.T) {
	f, _, _ := g3GranteeFixture(t, "create")
	stranger, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	f.br.Store = listingsUnreadable{f.br.Store}
	junk := bytes.Repeat([]byte("x"), 60<<10)
	for _, call := range []struct{ method, path string }{
		{http.MethodGet, "/api/sandbox?on_behalf_of=" + f.addr},
		{http.MethodGet, "/v1/account?on_behalf_of=" + f.addr},
		{http.MethodPost, "/api/sandbox?on_behalf_of=" + f.addr},
		{http.MethodGet, "/api/sandbox"},
		{http.MethodGet, "/api/grants"},
	} {
		body := &lateBody{rest: bytes.NewReader(junk)}
		req := httptest.NewRequest(call.method, "http://broker"+call.path, body)
		for name, value := range g2Sign(t, f, call.method, call.path, junk, stranger, "", nil) {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		f.br.Handler().ServeHTTP(rec, req)
		if body.read > 0 || rec.Code < 400 {
			t.Errorf("%s %s of a stranger with a body: %d, %d bytes read", call.method, call.path, rec.Code, body.read)
		}
	}
	path := "/api/sandbox?on_behalf_of=" + f.addr
	code, body := g2Call(t, f, http.MethodGet, path, nil, g2Sign(t, f, http.MethodGet, path, nil, stranger, "", nil))
	if code != http.StatusOK || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("a stranger's list: %d %s", code, body)
	}
}

type listingsUnreadable struct{ Store }

func (listingsUnreadable) ListBriefListings(context.Context) ([]Listing, error) {
	return nil, errors.New("the providers were read for somebody who has ordered nothing")
}

type noncesUnwritable struct{}

func (noncesUnwritable) Use(context.Context, string, time.Time) (bool, error) {
	return false, errors.New("disk I/O error")
}

type pendingUnreadable struct{ Store }

func (pendingUnreadable) PendingDeleteForAccount(context.Context, string, string) (bool, error) {
	return false, errors.New("disk I/O error")
}

// A store that fails says nothing about a signature, and nothing about a sandbox.
func TestAStoreThatFailsIsNoAnswerAboutTheRequest(t *testing.T) {
	f, appKey, app := g3GranteeFixture(t, "create", "delete")
	sbx := g4GranteeCreate(t, f, appKey)
	f.prov1.failMode = "delete_503"
	path := "/api/sandbox/" + sbx
	remove := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "http://broker"+path, nil)
		for name, value := range g2Sign(t, f, http.MethodDelete, path, nil, appKey, "", nil) {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		f.br.Handler().ServeHTTP(rec, req)
		return rec
	}
	for _, turn := range []string{"first", "second"} {
		if rec := remove(); rec.Code != http.StatusAccepted || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("the %s delete: %d %q %s", turn, rec.Code, rec.Header().Get("Content-Type"), rec.Body)
		}
	}
	real := f.br.Store
	f.br.Store = pendingUnreadable{real}
	if rec := remove(); rec.Code != http.StatusInternalServerError {
		t.Fatalf("a delete under way that cannot be read: %d %s", rec.Code, rec.Body)
	}
	f.br.Store = real

	f.br.userNonces = noncesUnwritable{}
	grantPath := "/api/grants/" + app
	code, body := g2Call(t, f, http.MethodDelete, grantPath, nil, g2Sign(t, f, http.MethodDelete, grantPath, nil, f.key, app, nil))
	wantRefusal(t, "a revocation whose nonce cannot be written", code, body, http.StatusInternalServerError, `"internal_error"`)
	code, body = g2Call(t, f, http.MethodGet, "/v1/admin/providers", nil, g2Sign(t, f, http.MethodGet, "/v1/admin/providers", nil, f.key, "", nil))
	wantRefusal(t, "an admin's request whose nonce cannot be written", code, body, http.StatusInternalServerError, `"internal_error"`)
}

// A wallet shows the message as it is written. Go takes a field whatever its
// letters' case, and the last of two.
func TestWhatAWalletShowsIsWhatIsAllowed(t *testing.T) {
	until := fmt.Sprint(g2Future())
	for name, body := range map[string]string{
		"another case":      `{"actions":["stop"],"valid_until":` + until + `,"Actions":["create","start"]}`,
		"the end twice":     `{"actions":["stop"],"valid_until":` + until + `,"valid_until":` + until + `}`,
		"a folding letter":  `{"actions":["stop"],"valid_until":` + until + `,"action` + "\u017f" + `":["create"]}`,
		"only another case": `{"ACTIONS":["stop"],"valid_until":` + until + `}`,
		"an escaped name":   `{"actions":["stop"],"valid_until":` + until + `,"\u0061ctions":["create"]}`,
		"an escaped action": `{"actions":["\u0063reate"],"valid_until":` + until + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			f, _, app := g2GranteeFixture(t)
			code, answer := g2Call(t, f, http.MethodPost, "/api/grants", []byte(body), g2Sign(t, f, http.MethodPost, "/api/grants", []byte(body), f.key, app, json.RawMessage(body)))
			if code != http.StatusBadRequest {
				t.Fatalf("%d %s", code, answer)
			}
			if left := liveGrants(t, f); len(left) != 0 {
				t.Fatalf("stored %+v", left)
			}
		})
	}
}

func TestAMessageNamesEachFieldOnce(t *testing.T) {
	f, _, app := g2GranteeFixture(t)
	wide := string(g2GrantBody([]string{"create", "start"}, g2Future()))
	shown := string(g2GrantBody([]string{"stop"}, g2Future()))
	sign := func(edit func(message string) string) map[string]string {
		headers := g2Sign(t, f, http.MethodPost, "/api/grants", []byte(wide), f.key, app, json.RawMessage(wide))
		raw, err := base64.StdEncoding.DecodeString(headers["X-Signed-Message"])
		if err != nil {
			t.Fatal(err)
		}
		edited := edit(string(raw))
		if edited == string(raw) {
			t.Fatalf("the test did not change the message: %s", raw)
		}
		return signRaw(t, f.key, edited)
	}
	for name, edit := range map[string]func(string) string{
		"a payload in another case": func(m string) string {
			return strings.Replace(m, `"payload":`+wide, `"payload":`+shown+`,"PAYLOAD":`+wide, 1)
		},
		"two payloads": func(m string) string {
			return strings.Replace(m, `"payload":`+wide, `"payload":`+shown+`,"payload":`+wide, 1)
		},
		"another app in another case": func(m string) string {
			return strings.Replace(m, `"resource_id":`, `"resource_id":"0x`+strings.Repeat("22", 20)+`","Resource_ID":`, 1)
		},
		"an escaped name": func(m string) string {
			return strings.Replace(m, `"payload":`, `"p\u0061yload":`, 1)
		},
		"another message behind it": func(m string) string {
			return m + "\n" + strings.Replace(m, wide, shown, 1)
		},
		"words behind it": func(m string) string { return m + "\n\nThis allows nothing." },
	} {
		code, answer := g2Call(t, f, http.MethodPost, "/api/grants", []byte(wide), sign(edit))
		wantRefusal(t, name, code, answer, http.StatusUnauthorized)
	}
	if left := liveGrants(t, f); len(left) != 0 {
		t.Fatalf("stored %+v", left)
	}
	// Fields the broker does not know are none of its business, nor is a line's end.
	code, answer := g2Call(t, f, http.MethodPost, "/api/grants", []byte(wide), sign(func(m string) string {
		return strings.Replace(m, `{"action":`, `{"note":"mine","action":`, 1) + "\n"
	}))
	if code != http.StatusOK {
		t.Fatalf("a message with a note of its own: %d %s", code, answer)
	}
}
