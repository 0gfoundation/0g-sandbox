package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestAGranteeStartsWhatItOrderedAfterTheUserStartedItWithAnotherKey(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	sbx := g4GranteeCreate(t, f, appKey)
	second, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(second.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-2", KeyID: addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-2/"+addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	start := "/api/sandbox/" + sbx + "/start"
	payer := func() string {
		orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
		if err != nil || len(orders) != 1 {
			t.Fatal(orders, err)
		}
		return orders[0].KeyID
	}
	if code, body := g2Call(t, f, http.MethodPost, start, nil, g2Sign(t, f, http.MethodPost, start, nil, second, "", nil)); code != http.StatusOK {
		t.Fatalf("the user's start with another key: %d %s", code, body)
	}
	if payer() != addr {
		t.Fatalf("%s pays after the user's own start", payer())
	}
	code, body := g2Call(t, f, http.MethodPost, start, nil, g2Sign(t, f, http.MethodPost, start, nil, appKey, "", nil))
	if code != http.StatusOK {
		t.Fatalf("the app's start is refused although its grant stands: %d %s", code, body)
	}
	if payer() != f.addr {
		t.Fatalf("%s pays after the app's start, not the key that allowed it", payer())
	}
}

func TestAGranteesRequestsDoNotWaitForTheRegistry(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	f.br.Resolver = g2BrokenResolver{Resolver: f.br.Resolver, app: "attestor"}
	code, body, _ := g3GranteeCreate(t, f, appKey, nil)
	if code != http.StatusOK {
		t.Fatalf("a create under a grant while the registry does not answer: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	start := "/api/sandbox/" + orders[0].SandboxID + "/start"
	if code, body := g2Call(t, f, http.MethodPost, start, nil, g2Sign(t, f, http.MethodPost, start, nil, appKey, "", nil)); code != http.StatusOK {
		t.Fatalf("a start under a grant while the registry does not answer: %d %s", code, body)
	}
}

func TestAnAppTakenOffTheListReadsNoAccountAndStartsNothing(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start", "stop")
	sbx := g4GranteeCreate(t, f, appKey)
	f.br.SetGranteeApps([]string{"another-app"})
	for _, ask := range []struct{ method, path, action string }{
		{http.MethodPost, "/api/sandbox/" + sbx + "/start", "start"},
		{http.MethodGet, "/v1/account?on_behalf_of=" + f.addr, "account"},
	} {
		code, body := g2Call(t, f, ask.method, ask.path, nil, g2Sign(t, f, ask.method, ask.path, nil, appKey, "", nil))
		if code != http.StatusForbidden || !strings.Contains(string(body), `"no_grant"`) || !strings.Contains(string(body), `"action":"`+ask.action+`"`) {
			t.Fatalf("%s %s: %d %s", ask.method, ask.path, code, body)
		}
	}
	stop := "/api/sandbox/" + sbx + "/stop"
	if code, body := g2Call(t, f, http.MethodPost, stop, nil, g2Sign(t, f, http.MethodPost, stop, nil, appKey, "", nil)); code != http.StatusOK {
		t.Fatalf("it cannot stop what it created: %d %s", code, body)
	}
}

type unreadableGrants struct{ Store }

func (unreadableGrants) GetGrant(context.Context, string, string) (*Grant, error) {
	return nil, errors.New("disk I/O error")
}

type unreadableOrders struct{ Store }

func (unreadableOrders) FindOrderByOrderer(context.Context, string, string) (*Order, error) {
	return nil, errors.New("disk I/O error")
}

func TestAStoreThatFailsIsNoMissingGrant(t *testing.T) {
	f, appKey, appAddr := g3GranteeFixture(t, "create", "start")
	sbx := g4GranteeCreate(t, f, appKey)
	store := f.br.Store
	f.br.Store = unreadableGrants{store}
	create, _, _ := g3GranteeCreate(t, f, appKey, nil)
	start := "/api/sandbox/" + sbx + "/start"
	started, _ := g2Call(t, f, http.MethodPost, start, nil, g2Sign(t, f, http.MethodPost, start, nil, appKey, "", nil))
	look := "/api/grants/" + f.addr + "/" + appAddr
	looked, _ := g2Call(t, f, http.MethodGet, look, nil, g2Sign(t, f, http.MethodGet, look, nil, appKey, "", nil))
	f.br.Store = unreadableOrders{store}
	get := "/api/sandbox/" + sbx
	got, _ := g2Call(t, f, http.MethodGet, get, nil, g2Sign(t, f, http.MethodGet, get, nil, appKey, "", nil))
	for what, code := range map[string]int{"create": create, "start": started, "lookup": looked, "get": got} {
		if code != http.StatusInternalServerError {
			t.Errorf("%s while the store fails: %d", what, code)
		}
	}
}

func TestAnAddressWithoutItsPrefixIsTheSameAddress(t *testing.T) {
	f, appKey, appAddr := g2GranteeFixture(t)
	bare := strings.ToUpper(appAddr[2:])
	body := g2GrantBody([]string{"create"}, g2Future())
	if code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, bare, json.RawMessage(body))); code != http.StatusOK || !strings.Contains(string(resp), appAddr) {
		t.Fatalf("grant for %s: %d %s", bare, code, resp)
	}
	path := "/api/sandbox?on_behalf_of=" + strings.ToUpper(f.addr[2:])
	order := createBody(f, nil)
	if code, resp := g2Call(t, f, http.MethodPost, path, order, g2Sign(t, f, http.MethodPost, path, order, appKey, "", nil)); code != http.StatusOK {
		t.Fatalf("create for %s: %d %s", path, code, resp)
	}
	revoke := "/api/grants/" + bare
	if code, resp := g2Call(t, f, http.MethodDelete, revoke, nil, g2Sign(t, f, http.MethodDelete, revoke, nil, f.key, bare, nil)); code != http.StatusOK || !strings.Contains(string(resp), `"revoked":true`) {
		t.Fatalf("revoke for %s: %d %s", bare, code, resp)
	}
}

func TestOnBehalfOfIsRefusedWhereItMeansNothing(t *testing.T) {
	f, _, appAddr := g2GranteeFixture(t)
	q := "?on_behalf_of=" + appAddr
	for _, ask := range []struct{ method, path, resource string }{
		{http.MethodPost, "/api/grants" + q, appAddr},
		{http.MethodGet, "/api/grants" + q, ""},
		{http.MethodDelete, "/api/grants/" + appAddr + q, appAddr},
		{http.MethodGet, "/api/grants/" + f.addr + "/" + appAddr + q, ""},
		{http.MethodGet, "/api/sandbox/sbx-1" + q, ""},
		{http.MethodDelete, "/api/sandbox/sbx-1" + q, ""},
		{http.MethodPost, "/api/sandbox/sbx-1/ssh-access" + q, ""},
		{http.MethodGet, "/api/sandbox?on_behalf_of=" + appAddr + ";x", ""},
	} {
		code, body := g2Call(t, f, ask.method, ask.path, nil, g2Sign(t, f, ask.method, ask.path, nil, f.key, ask.resource, nil))
		if code != http.StatusBadRequest || !strings.Contains(string(body), `"field":"on_behalf_of"`) {
			t.Errorf("%s %s: %d %s", ask.method, ask.path, code, body)
		}
	}
}

func TestAnAppWithAnAccountOfItsOwnIsServedAsAnyKey(t *testing.T) {
	f, appKey, appAddr := g3GranteeFixture(t, "create")
	f.accounts.keys[appAddr] = Key{AccountID: "acc-app", PrincipalID: "pr-app", KeyID: appAddr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-app/pr-app/"+appAddr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-app", LeftMicros: left(1_000_000_000)}}}
	order := createBody(f, nil)
	if code, resp := g2Call(t, f, http.MethodPost, "/api/sandbox", order, g2Sign(t, f, http.MethodPost, "/api/sandbox", order, appKey, "", nil)); code != http.StatusOK {
		t.Fatalf("its own create: %d %s", code, resp)
	}
	own, err := f.store.ListOrdersByAccount(context.Background(), "acc-app", OrderOpen)
	if err != nil || len(own) != 1 || own[0].OrderedBy != "" {
		t.Fatal(own, err)
	}
	for _, ask := range []struct{ method, path string }{
		{http.MethodGet, "/api/sandbox/" + own[0].SandboxID},
		{http.MethodPost, "/api/sandbox/" + own[0].SandboxID + "/stop"},
		{http.MethodDelete, "/api/sandbox/" + own[0].SandboxID},
	} {
		if code, resp := g2Call(t, f, ask.method, ask.path, nil, g2Sign(t, f, ask.method, ask.path, nil, appKey, "", nil)); code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", ask.method, ask.path, code, resp)
		}
	}
}

func TestWhatAnAppDeletedIsGoneAlsoWhileTheAccountServiceIsDown(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	path := "/api/sandbox/" + g4GranteeCreate(t, f, appKey)
	if code, resp := g2Call(t, f, http.MethodDelete, path, nil, g2Sign(t, f, http.MethodDelete, path, nil, appKey, "", nil)); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, resp)
	}
	f.accounts.lookupHook = func(string) (Key, error) { return Key{}, errors.New("no answer") }
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if code, resp := g2Call(t, f, method, path, nil, g2Sign(t, f, method, path, nil, appKey, "", nil)); code != http.StatusNotFound || !strings.Contains(string(resp), "not_found") {
			t.Fatalf("%s of a deleted sandbox: %d %s", method, code, resp)
		}
	}
}

func TestAGrantToAnAppThatAnswersDoesNotWaitForAnother(t *testing.T) {
	f, _, appAddr := g2GranteeFixture(t)
	f.br.Resolver = hangingResolver{Resolver: f.br.Resolver, app: "a-hanging-app"}
	body := g2GrantBody([]string{"create"}, g2Future())
	for _, apps := range [][]string{{"attestor", "a-hanging-app"}, {"a-hanging-app", "attestor"}} {
		f.br.SetGranteeApps(apps)
		began := time.Now()
		code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, appAddr, json.RawMessage(body)))
		if code != http.StatusOK || time.Since(began) > time.Second {
			t.Fatalf("%v, after %s: %d %s", apps, time.Since(began), code, resp)
		}
	}
}

func TestOnBehalfOfTwoKeysIsRefusedAlsoWhenTheFirstAllowedIt(t *testing.T) {
	f, appKey, appAddr := g2GranteeFixture(t)
	g3GrantSetup(t, f, appAddr, "create")
	path := "/api/sandbox?on_behalf_of=" + f.addr + "&on_behalf_of=0x" + strings.Repeat("11", 20)
	body := createBody(f, nil)
	code, resp := g2Call(t, f, http.MethodPost, path, body, g2Sign(t, f, http.MethodPost, path, body, appKey, "", nil))
	if code != http.StatusBadRequest || !strings.Contains(string(resp), `"field":"on_behalf_of"`) {
		t.Fatalf("%d %s", code, resp)
	}
}

type hangingResolver struct {
	appauth.Resolver
	app string
}

func (r hangingResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	if appID == r.app {
		<-ctx.Done()
		return common.Address{}, nil, time.Time{}, ctx.Err()
	}
	return r.Resolver.Resolve(ctx, appID)
}

func TestTheGrantQueriesReadNoWholeTable(t *testing.T) {
	s := openTestStore(t)
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"an order of an app":           {findOrderByOrdererSQL, []any{"0xa", "sbx"}},
		"the orders of an app for one": {`SELECT ` + orderCols + ` FROM orders WHERE ` + orderedForCond, []any{"0xa", "0xb"}},
		"whether a grantee is known":   {granteeKnownSQL, []any{"0xa", "0xa"}},
	} {
		rows, err := s.db.Query("EXPLAIN QUERY PLAN "+q.sql, q.args...)
		if err != nil {
			t.Fatal(name, err)
		}
		for rows.Next() {
			var a, b, c any
			var step string
			if err := rows.Scan(&a, &b, &c, &step); err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(step, "SCAN") && !strings.Contains(step, "CONSTANT ROW") {
				t.Errorf("%s: %s", name, step)
			}
		}
		rows.Close()
	}
}

func TestOnlyANamedAppCanBeAllowed(t *testing.T) {
	f, _, _ := g2GranteeFixture(t)
	stranger := "0x" + strings.Repeat("11", 20)
	body := g2GrantBody([]string{"create"}, g2Future())
	code, resp := g2Call(t, f, http.MethodPost, "/api/grants", body, g2Sign(t, f, http.MethodPost, "/api/grants", body, f.key, stranger, json.RawMessage(body)))
	if code != http.StatusForbidden || g2ErrorText(resp) != "grantee_not_allowed" {
		t.Fatalf("%d %s", code, resp)
	}
	if g, err := f.store.GetGrant(context.Background(), f.addr, stranger); err != nil || g != nil {
		t.Fatalf("a refused grant was kept: %+v %v", g, err)
	}
}

func TestAGrantIsShownToItsTwoSidesOnly(t *testing.T) {
	f, appKey, appAddr := g2GranteeFixture(t)
	g3GrantSetup(t, f, appAddr, "create")
	stranger, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/grants/" + f.addr + "/" + appAddr
	for _, ask := range []struct {
		who  string
		key  *ecdsa.PrivateKey
		want int
	}{{"the key that allowed", f.key, http.StatusOK}, {"the app", appKey, http.StatusOK}, {"a stranger", stranger, http.StatusNotFound}} {
		code, resp := g2Call(t, f, http.MethodGet, path, nil, g2Sign(t, f, http.MethodGet, path, nil, ask.key, "", nil))
		if code != ask.want || (ask.want == http.StatusNotFound && g2ErrorText(resp) != "no grant") {
			t.Errorf("%s: %d %s", ask.who, code, resp)
		}
	}
}

func TestARevocationNamesTheAppInItsMessage(t *testing.T) {
	f, _, appAddr := g2GranteeFixture(t)
	g3GrantSetup(t, f, appAddr, "create")
	path := "/api/grants/" + appAddr
	code, resp := g2Call(t, f, http.MethodDelete, path, nil, g2Sign(t, f, http.MethodDelete, path, nil, f.key, "0x"+strings.Repeat("11", 20), nil))
	if code != http.StatusUnauthorized {
		t.Fatalf("%d %s", code, resp)
	}
	if g, err := f.store.GetGrant(context.Background(), f.addr, appAddr); err != nil || g == nil {
		t.Fatalf("the grant is gone: %v", err)
	}
}
