package acctbroker

import (
	"context"
	"strings"
	"testing"
	"time"

	"net/http"
)

func TestSandboxIDEveryPathThatBuildsAURLEscapesIt(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) { return 200, []byte(`{}`), nil }}
	f.br.ProviderGateway = gw
	if err := f.store.EnqueueProviderDelete(context.Background(), "ord-old", "prov-1", "a b/c", []byte(`{}`), f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	paths := []string{}
	for _, c := range gw.calls {
		paths = append(paths, c.path)
	}
	gw.mu.Unlock()
	found := false
	for _, p := range paths {
		if p == "/api/sandbox/a%20b%2Fc" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the queued delete of a legacy id went out as %v, want the id escaped", paths)
	}

	if err := f.store.CreateOrder(context.Background(), openOrder("ord-txt", "prov-1", "a b", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	code, body := f.call(t, http.MethodGet, "/api/sandbox/a%20b", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get a sandbox whose id needs escaping: %d %s", code, body)
	}
	gw.mu.Lock()
	paths = []string{}
	for _, c := range gw.calls {
		paths = append(paths, c.path)
	}
	gw.mu.Unlock()
	forwarded := ""
	for _, p := range paths {
		if strings.HasPrefix(p, "/api/sandbox/") && strings.Contains(p, "a") {
			forwarded = p
		}
	}
	if forwarded != "/api/sandbox/a%20b" {
		t.Fatalf("the forward went out as %q, want \"/api/sandbox/a%%20b\"", forwarded)
	}
}

func TestSandboxIDValidAcceptsOnlyPlainShortIDs(t *testing.T) {
	ok := []string{"a", "0", "abc123", "a.b-c_d", "A-Z", "9z", strings.Repeat("a", 128)}
	for _, id := range ok {
		if !validSandboxID(id) {
			t.Errorf("validSandboxID(%q) = false, want true", id)
		}
	}
	bad := []string{
		"", ".a", "_a", "-a", "a/b", "a?b", "../x", "a b", "é", "a\x00",
		strings.Repeat("a", 129), strings.Repeat("a", 40<<10), strings.Repeat("é", 6<<10),
	}
	for _, id := range bad {
		if validSandboxID(id) {
			t.Errorf("validSandboxID(%q) = true, want false", id)
		}
	}
}

func TestAnUnansweredCreateIsRepeatedOnlyToAProviderThatIsStillTrusted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		then  func(t *testing.T, f *userFixture)
		again int
	}{
		{"nothing has changed", func(*testing.T, *userFixture) {}, 1},
		{"its code is not approved any more", func(t *testing.T, f *userFixture) {
			f.br.CodeReader = &e2Code{running: e3WrongRunning()}
			if err := f.br.RefreshListings(context.Background()); err != nil {
				t.Fatal(err)
			}
		}, 0},
		{"an admin has stopped it", func(t *testing.T, f *userFixture) {
			if ok, err := f.store.StopListing(context.Background(), "prov-1", "0xadmin", "not trusted", 5); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			clock := &clockBox{t: f.br.Now()}
			f.br.Now = clock.Now
			f.addListings()
			gw := &silentGateway{}
			f.br.ProviderGateway = gw
			if code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
				b["provider_app_id"], b["env"] = "prov-1", map[string]string{"API_TOKEN": "customer-secret"}
			}), nil); code != http.StatusGatewayTimeout {
				t.Fatalf("create: %d %s", code, body)
			}
			tc.then(t, f)
			gw.bodies = nil
			clock.advance(200 * time.Second)
			if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(gw.bodies) != tc.again {
				t.Fatalf("the customer's env went out %d times more, want %d", len(gw.bodies), tc.again)
			}
		})
	}
}

func TestG3AppTakenOffTheListCreatesNothing(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	f.br.SetGranteeApps(nil)
	code, resp, _ := g3GranteeCreate(t, f, appKey, nil)
	if code != http.StatusForbidden || g2ErrorText(resp) != "grantee_not_allowed" {
		t.Fatalf("an app off the list must not create: %d %s", code, resp)
	}
	path := "/api/sandbox?on_behalf_of=" + f.addr
	hdrList := g2Sign(t, f, http.MethodGet, path, nil, appKey, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodGet, path, nil, hdrList)
	if code2 != http.StatusOK || strings.Contains(string(resp2), "error") {
		t.Fatalf("an app off the list that has ordered nothing has an empty list: %d %s", code2, resp2)
	}
}

func TestG5OrderedByNamesTheAppInTheAccountToo(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	sbx := g4GranteeCreate(t, f, appKey)
	var asked bool
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		asked = true
		return http.StatusOK, []byte(`[{"id":"` + sbx + `","state":"stopped","desiredState":"running"}]`), nil
	})
	code, body := f.call(t, http.MethodGet, "/v1/account", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("account: %d %s", code, body)
	}
	if !asked {
		t.Fatal("the account view did not ask a provider")
	}
	if !strings.Contains(string(body), `"ordered_by":"attestor"`) || !strings.Contains(string(body), `"ordered_at":`) {
		t.Fatalf("the account view hides who ordered, or when: %s", body)
	}
}

func TestQ1HangupDuringPlacementLeavesAnOpenOrder(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{}
	gw.script = func(b9Call) (int, []byte, error) {
		return 200, []byte(`{"id":"sbx-1","cpu":2,"memory":4,"disk":10}`), nil
	}
	f.br.ProviderGateway = gw
	ctx, cancel := context.WithCancel(context.Background())
	f.br.Store = q1HangupStore{Store: f.store, before: cancel}
	if code, body := q1CallCtx(t, f, ctx, http.MethodPost, "/api/sandbox", createBody(f, nil)); code != http.StatusOK {
		t.Fatalf("code = %d body %s", code, body)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil || len(orders) != 1 || orders[0].State != OrderOpen || orders[0].SandboxID != "sbx-1" || gw.callCount() != 1 {
		t.Fatalf("%d calls, orders %+v %v", gw.callCount(), orders, err)
	}
}

func TestR7PlacingForwardRowIsGoneOnceTheOrderOpens(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw := `{"snapshot":"agentdna-base","env":{"SECRET":"r7-env-marker-value"}}`
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", []byte(raw), nil)
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %s", code, resp)
	}
	rows, err := f.store.ListPlacingForwards(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if strings.Contains(string(r.ForwardBody), "r7-env-marker-value") {
			t.Fatalf("the env value is still stored after the order opened")
		}
	}
}

func TestR7bCreateWithoutIdOnA2xxStaysPlacingForTheReaper(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.oneShotStatus = http.StatusNoContent
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusBadGateway {
		t.Fatalf("create against a 204 answer: code %d, want 502", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderPlacing {
		t.Fatalf("orders after a 204 create = %+v, want placing", orders)
	}
	c := &clockBox{t: f.br.Now()}
	f.br.Now = c.Now
	c.advance(200 * time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	orders, _ = f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders after the reaper = %+v, want abandoned", orders)
	}
	if f.prov1.creates.Load() != 2 {
		t.Fatalf("the reaper did not repeat the create: %d creates", f.prov1.creates.Load())
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), f.br.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SandboxID == "" {
		t.Fatalf("queued deletes = %+v", rows)
	}
}

func TestR7bEnvIsGoneFromTheDatabaseOnceTheOrderOpens(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	r7bAssertNoEnvMarker(t, f, "open")
}

func TestR7bEnvIsGoneFromTheDatabaseAfterAbandon(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.failMode = "400"
	code, parsed := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusBadRequest {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	r7bAssertNoEnvMarker(t, f, "abandon")
}
