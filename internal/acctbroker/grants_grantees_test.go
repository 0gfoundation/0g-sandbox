package acctbroker

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/ecdsa"
	"encoding/json"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"net/http"
)

func TestG3GranteeListGroupsByProviderAndAccountOfTheOrders(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	code, _, _ := g3GranteeCreate(t, f, appKey, nil)
	if code != http.StatusOK {
		t.Fatalf("grantee create: %d", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o := orders[len(orders)-1]
	f.accounts.keys[f.addr] = Key{AccountID: "acc-2", PrincipalID: "pr-2", KeyID: f.addr, Products: []string{"sandbox"}}
	var payloads []string
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, p string, _, payload []byte) (int, []byte, error) {
		payloads = append(payloads, string(payload))
		return http.StatusOK, []byte(`[{"id":"` + o.SandboxID + `","state":"stopped"}]`), nil
	})
	path := "/api/sandbox?on_behalf_of=" + f.addr
	hdrList := g2Sign(t, f, http.MethodGet, path, nil, appKey, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodGet, path, nil, hdrList)
	if code2 != http.StatusOK {
		t.Fatalf("grantee list after the key moved: %d %s", code2, resp2)
	}
	if len(payloads) != 1 || !strings.Contains(payloads[0], `"account_id":"acc-1"`) || !strings.Contains(payloads[0], `"key_id":"`+f.addr) {
		t.Fatalf("the provider was asked about the key's new account: %s", payloads)
	}
	var got []map[string]any
	json.Unmarshal(resp2, &got)
	if len(got) != 1 || got[0]["state"] != "stopped" {
		t.Fatalf("the grantee's list after the key moved = %s", resp2)
	}
}

func g3GranteeFixture(t *testing.T, actions ...string) (*userFixture, *ecdsa.PrivateKey, string) {
	f, appKey, appAddr := g2GranteeFixture(t)
	g3GrantSetup(t, f, appAddr, actions...)
	return f, appKey, appAddr
}

func TestG4GranteeStopsDeletesAndGetsWithoutTheAccountService(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start", "stop", "delete")
	sbx := g4GranteeCreate(t, f, appKey)
	f.accounts.failFor.Store(1)
	get := "/api/sandbox/" + sbx
	hdrGet := g2Sign(t, f, http.MethodGet, get, nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodGet, get, nil, hdrGet)
	if code != http.StatusOK {
		t.Fatalf("the grantee's get while the account service is down: %d %s", code, body)
	}
	hdrStop := g2Sign(t, f, http.MethodPost, get+"/stop", nil, appKey, "", nil)
	code2, body2 := g2Call(t, f, http.MethodPost, get+"/stop", nil, hdrStop)
	if code2 != http.StatusOK {
		t.Fatalf("the grantee's stop while the account service is down: %d %s", code2, body2)
	}
	f.prov1.failMode = "delete_503"
	hdrDel := g2Sign(t, f, http.MethodDelete, get, nil, appKey, "", nil)
	code3, body3 := g2Call(t, f, http.MethodDelete, get, nil, hdrDel)
	if code3 != http.StatusAccepted || !strings.Contains(string(body3), "deleting") {
		t.Fatalf("the grantee's delete while the account service is down: %d %s", code3, body3)
	}
	hdrDel2 := g2Sign(t, f, http.MethodDelete, get, nil, appKey, "", nil)
	code4, body4 := g2Call(t, f, http.MethodDelete, get, nil, hdrDel2)
	if code4 != http.StatusAccepted || !strings.Contains(string(body4), "deleting") {
		t.Fatalf("a repeated delete must be answered 202 while under way: %d %s", code4, body4)
	}
}

func TestG4GranteeGets404NotUnknownKeyForWhatIsNotItsOwn(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	g3GrantSetup(t, f, strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex()), "start")
	code0, body0 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code0 != http.StatusOK {
		t.Fatalf("the key's own create: %d %s", code0, body0)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	own := orders[len(orders)-1].SandboxID
	hdrStrange := g2Sign(t, f, http.MethodGet, "/api/sandbox/never-made", nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodGet, "/api/sandbox/never-made", nil, hdrStrange)
	if code != http.StatusNotFound || !strings.Contains(string(body), "not_found") {
		t.Fatalf("a sandbox that is gone must be not_found for a grantee: %d %s", code, body)
	}
	hdrOwn := g2Sign(t, f, http.MethodGet, "/api/sandbox/"+own, nil, appKey, "", nil)
	code2, body2 := g2Call(t, f, http.MethodGet, "/api/sandbox/"+own, nil, hdrOwn)
	if code2 == http.StatusForbidden && strings.Contains(string(body2), "unknown_key") {
		t.Fatalf("what somebody else created must not answer unknown_key: %d %s", code2, body2)
	}
	if code2 != http.StatusNotFound {
		t.Fatalf("what somebody else created must be not_found for a grantee: %d %s", code2, body2)
	}
}

func g2ErrorText(body []byte) string {
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	text, _ := parsed["error"].(string)
	return text
}

func TestG4GranteeStartNeedsItsGrantAndTheSameAccount(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create")
	sbx := g4GranteeCreate(t, f, appKey)
	f.accounts.failFor.Store(0)
	hdrStart := g2Sign(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, hdrStart)
	if code != http.StatusForbidden || !strings.Contains(string(body), "no_grant") || !strings.Contains(string(body), "start") {
		t.Fatalf("a start without the start grant: %d %s", code, body)
	}
	g3GrantSetup(t, f, strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex()), "start")
	code2, body2 := g2Call(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, g2Sign(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, appKey, "", nil))
	if code2 != http.StatusOK {
		t.Fatalf("a start with the grant: %d %s", code2, body2)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o := orders[len(orders)-1]
	if o.PrincipalID != "pr-1" || o.KeyID != f.addr {
		t.Fatalf("the start must move the order to the paying key: %+v", o)
	}
	f.accounts.keys[f.addr] = Key{AccountID: "acc-2", PrincipalID: "pr-2", KeyID: f.addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-2/pr-2/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-2", LeftMicros: left(1_000_000_000)}}}
	code3, body3 := g2Call(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, g2Sign(t, f, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, appKey, "", nil))
	if code3 != http.StatusForbidden || g2ErrorText(body3) != "payer_moved" {
		t.Fatalf("a start of a key that left the order's account: %d %s", code3, body3)
	}
}

func TestG4GranteeStartAndStopPayloadNameTheOrdersOwnTriple(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	sbx := g4GranteeCreate(t, f, appKey)
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o := orders[len(orders)-1]
	o.State = OrderOpen
	var payloads []string
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		payloads = append(payloads, method+" "+path+" "+string(payload))
		if method == http.MethodDelete {
			return http.StatusOK, []byte(`{}`), nil
		}
		return http.StatusOK, []byte(`{"id":"` + sbx + `","state":"started"}`), nil
	})
	startPath := "/api/sandbox/" + sbx + "/start"
	hdrStart := g2Sign(t, f, http.MethodPost, startPath, nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodPost, startPath, nil, hdrStart)
	if code != http.StatusOK {
		t.Fatalf("grantee start: %d %s", code, body)
	}
	if len(payloads) != 1 || !strings.Contains(payloads[0], `"account_id":"acc-1"`) || !strings.Contains(payloads[0], `"key_id":"`+f.addr+`"`) {
		t.Fatalf("the start payload = %s", payloads)
	}
	delPath := "/api/sandbox/" + sbx
	hdrDel := g2Sign(t, f, http.MethodDelete, delPath, nil, appKey, "", nil)
	code2, body2 := g2Call(t, f, http.MethodDelete, delPath, nil, hdrDel)
	if code2 != http.StatusOK {
		t.Fatalf("grantee delete: %d %s", code2, body2)
	}
	if len(payloads) != 2 || !strings.Contains(payloads[1], "DELETE /api/sandbox/"+sbx) ||
		!strings.Contains(payloads[1], `"account_id":"acc-1"`) || !strings.Contains(payloads[1], `"key_id":"`+f.addr+`"`) {
		t.Fatalf("the delete payload = %s", payloads)
	}
}

func g4GranteeCreate(t *testing.T, f *userFixture, appKey *ecdsa.PrivateKey) string {
	t.Helper()
	path := "/api/sandbox?on_behalf_of=" + f.addr
	body := createBody(f, nil)
	hdr := g2Sign(t, f, http.MethodPost, path, body, appKey, "", nil)
	code, resp := g2Call(t, f, http.MethodPost, path, body, hdr)
	if code != http.StatusOK {
		t.Fatalf("the grantee's create: %d %s", code, resp)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil || len(orders) == 0 {
		t.Fatalf("orders: %v %v", orders, err)
	}
	return orders[len(orders)-1].SandboxID
}

func TestG5GranteeCreateAndStartWriteTheirLogLines(t *testing.T) {
	f, appKey, _ := g3GranteeFixture(t, "create", "start")
	core, logs := observer.New(zap.InfoLevel)
	restore := zap.ReplaceGlobals(zap.New(core))
	defer restore()
	sbx := g4GranteeCreate(t, f, appKey)
	startPath := "/api/sandbox/" + sbx + "/start"
	hdrStart := g2Sign(t, f, http.MethodPost, startPath, nil, appKey, "", nil)
	code, body := g2Call(t, f, http.MethodPost, startPath, nil, hdrStart)
	if code != http.StatusOK {
		t.Fatalf("grantee start: %d %s", code, body)
	}
	restore()
	found := map[string]bool{}
	for _, entry := range logs.All() {
		fields := entry.ContextMap()
		app, _ := fields["app"].(string)
		action, _ := fields["action"].(string)
		order, _ := fields["order"].(string)
		key, _ := fields["key"].(string)
		if app == "attestor" && order != "" && key == f.addr {
			found[action] = true
		}
		for _, v := range entry.ContextMap() {
			if s, ok := v.(string); ok && strings.HasPrefix(s, "0x") && len(s) == 130 {
				t.Fatalf("a signature reached a log")
			}
		}
	}
	if !found["create"] || !found["start"] {
		t.Fatalf("the grantee's create and start did not each write their line: %v", found)
	}
}

func g2Future() int64 {
	return time.Unix(1800000000, 0).Add(24 * time.Hour).Unix()
}

func TestGMatrixStartByAnotherKeyThenByTheGranteeAgain(t *testing.T) {
	f, appKey, sbx := gMatrixGranteeWithSandbox(t, "create", "start")
	member, _ := crypto.GenerateKey()
	mAddr := strings.ToLower(crypto.PubkeyToAddress(member.PublicKey).Hex())
	f.accounts.keys[mAddr] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: mAddr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-1/"+mAddr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	code, respb := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, f.signUserReq(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, member))
	if code != http.StatusConflict || !strings.Contains(string(respb), "ordered_by_app") {
		t.Fatalf("start by another key of the account: %d %s", code, respb)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o := orders[len(orders)-1]
	if o.KeyID != f.addr {
		t.Fatalf("the refused start moved the paying key: %+v", o)
	}
	startPath := "/api/sandbox/" + sbx + "/start"
	hdr := g2Sign(t, f, http.MethodPost, startPath, nil, appKey, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodPost, startPath, nil, hdr)
	if code2 != http.StatusOK {
		t.Fatalf("the grantee's start with the grant it ordered under: %d %s", code2, resp2)
	}
	orders2, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o2 := orders2[len(orders2)-1]
	if o2.KeyID != f.addr || o2.OrderedByApp != "attestor" {
		t.Fatalf("the grantee's start is not paid by the key that allowed it: %+v", o2)
	}
	appAddr := strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex())
	if _, err := f.store.DeleteGrant(context.Background(), f.addr, appAddr); err != nil {
		t.Fatal(err)
	}
	if err := f.store.PutGrant(context.Background(), Grant{Owner: mAddr, Grantee: appAddr, AppID: "attestor", Actions: []string{"start"}, ValidUntil: g2Future(), CreatedAt: 1800000000}); err != nil {
		t.Fatal(err)
	}
	hdr2 := g2Sign(t, f, http.MethodPost, startPath, nil, appKey, "", nil)
	code3, resp3 := g2Call(t, f, http.MethodPost, startPath, nil, hdr2)
	if code3 != http.StatusForbidden || !strings.Contains(string(resp3), "no_grant") {
		t.Fatalf("a start with the grant of a key the sandbox was not ordered for: %d %s", code3, resp3)
	}
}

func g3GranteeCreateCall(t *testing.T, f *userFixture, appKey *ecdsa.PrivateKey) (int, []byte, string) {
	return g3GranteeCreate(t, f, appKey, nil)
}

func TestGMatrixABudgetUsedUpRefusesAGranteeCreateToo(t *testing.T) {
	for _, scope := range []string{"account", "principal", "key"} {
		t.Run(scope, func(t *testing.T) {
			f, appKey, appAddr := g3GranteeFixture(t, "create")
			sc := Scope{Kind: scope, ID: "whatever", LeftMicros: left(1)}
			if scope == "account" {
				sc.ID = "acc-1"
			}
			if scope == "principal" {
				sc.ID = "pr-1"
			}
			if scope == "key" {
				sc.ID = strings.ToLower(f.addr)
			}
			f.accounts.verdicts["acc-1/pr-1/"+strings.ToLower(f.addr)] = Verdict{Serve: true, Scopes: []Scope{sc}}
			code, resp, _ := g3GranteeCreateCall(t, f, appKey)
			if code != http.StatusForbidden || !strings.Contains(string(resp), "insufficient_balance") {
				t.Fatalf("a create against a used-up %s scope: %d %s", scope, code, resp)
			}
			_ = appAddr
		})
	}
}

func TestGMatrixTheAccountServiceDownLetsTheGranteeListButNotStart(t *testing.T) {
	f, appKey, sbx := gMatrixGranteeWithSandbox(t, "create", "start")
	f.accounts.failFor.Store(1)
	listPath := "/api/sandbox?on_behalf_of=" + f.addr
	hdrList := g2Sign(t, f, http.MethodGet, listPath, nil, appKey, "", nil)
	code, resp := g2Call(t, f, http.MethodGet, listPath, nil, hdrList)
	if code != http.StatusOK || strings.Contains(string(resp), "error") {
		t.Fatalf("the grantee's list with the account service down: %d %s", code, resp)
	}
	startPath := "/api/sandbox/" + sbx + "/start"
	hdrStart := g2Sign(t, f, http.MethodPost, startPath, nil, appKey, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodPost, startPath, nil, hdrStart)
	if code2 != http.StatusServiceUnavailable || !strings.Contains(string(resp2), "account_unavailable") {
		t.Fatalf("the grantee's start with the account service down: %d %s", code2, resp2)
	}
}

func g2GrantBody(actions []string, validUntil int64) []byte {
	raw, _ := json.Marshal(map[string]any{"actions": actions, "valid_until": validUntil})
	return raw
}

func TestGMatrixTwoGrantsAtOnceLeaveOne(t *testing.T) {
	f, _, appAddr := g3GranteeFixture(t, "create")
	one := g2GrantBody([]string{"create"}, g2Future())
	two := g2GrantBody([]string{"start"}, g2Future()+999)
	var wg sync.WaitGroup
	results, stored := make([]int, 2), make([]Grant, 2)
	for i, b := range [][]byte{one, two} {
		wg.Add(1)
		go func(i int, b []byte) {
			defer wg.Done()
			hdr := g2Sign(t, f, http.MethodPost, "/api/grants", b, f.key, appAddr, json.RawMessage(b))
			c, answer := g2Call(t, f, http.MethodPost, "/api/grants", b, hdr)
			results[i] = c
			json.Unmarshal(answer, &stored[i]) //nolint:errcheck
		}(i, b)
	}
	wg.Wait()
	grants, err := f.store.GrantsOfOwner(context.Background(), f.addr)
	if err != nil || len(grants) != 1 {
		t.Fatalf("two grants at once left %d rows: %v", len(grants), err)
	}
	if grants[0].KeyID == "" {
		t.Fatal("the grant does not say whose key paid when it was given")
	}
	grants[0].KeyID = "" // no answer names it
	// The one that came in first is stored first, or is told that it is superseded.
	for i, code := range results {
		live := code == http.StatusOK && reflect.DeepEqual(stored[i], grants[0])
		if code != http.StatusOK && code != http.StatusConflict || code == http.StatusConflict && results[1-i] != http.StatusOK {
			t.Fatalf("two grants at once: %v", results)
		}
		if live {
			return
		}
	}
	t.Fatalf("what is stored was answered to nobody: %+v, answers %+v %v", grants[0], stored, results)
}

func TestGMatrixAGrantThatEndsUnderACreateDoesNotTakeItBack(t *testing.T) {
	f, appKey, appAddr := g3GranteeFixture(t, "create")
	release := make(chan struct{})
	var arrived sync.WaitGroup
	arrived.Add(1)
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		if method == http.MethodPost && path == "/api/sandbox" {
			arrived.Done()
			<-release
			return http.StatusOK, []byte(`{"id":"sbx-mid","provider_app_id":"prov-1","state":"started","cpu":2,"memory":4,"disk":10,"desiredState":"running"}`), nil
		}
		return http.StatusOK, []byte(`{}`), nil
	})
	done := make(chan int)
	go func() {
		code, resp, _ := g3GranteeCreateCall(t, f, appKey)
		if code != http.StatusOK {
			t.Errorf("the create under way: %d %s", code, resp)
		}
		done <- code
	}()
	arrived.Wait()
	if _, err := f.store.DeleteGrant(context.Background(), f.addr, appAddr); err != nil {
		t.Fatal(err)
	}
	close(release)
	if c := <-done; c != http.StatusOK {
		t.Fatalf("the create did not finish: %d", c)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) == 0 || orders[len(orders)-1].State != OrderOpen {
		t.Fatalf("the order of the finishing create: %+v", orders)
	}
}

func TestGMatrixTheGranteeMessagesAreBoundToTheirRequests(t *testing.T) {
	f, appKey, appAddr := g3GranteeFixture(t, "create")
	_ = appAddr
	path := "/api/sandbox?on_behalf_of=" + f.addr
	body := createBody(f, nil)
	hdr := g2Sign(t, f, http.MethodPost, path, body, appKey, "", nil)
	other := createBody(f, func(b map[string]any) { b["name"] = "another-body" })
	code, resp := g2Call(t, f, http.MethodPost, path, other, hdr)
	if code != http.StatusUnauthorized {
		t.Fatalf("another body than the one signed: %d %s", code, resp)
	}
	wrongBroker := g2SignWithProvider(t, f, http.MethodPost, path, body, appKey, "", nil, "0x"+strings.Repeat("77", 20))
	code2, resp2 := g2Call(t, f, http.MethodPost, path, body, wrongBroker)
	if code2 != http.StatusUnauthorized {
		t.Fatalf("a message for another broker: %d %s", code2, resp2)
	}
	hdr3 := g2Sign(t, f, http.MethodPost, path, body, appKey, "", nil)
	code3, _ := g2Call(t, f, http.MethodPost, path, body, hdr3)
	if code3 == http.StatusUnauthorized && strings.Contains(string(resp), "unauthorized") {
		t.Fatalf("the good request was refused after the tampered ones: %d", code3)
	}
	if code3 != http.StatusOK {
		t.Fatalf("the good request after the tampered ones: %d", code3)
	}
	code4, _ := g2Call(t, f, http.MethodPost, path, body, hdr3)
	if code4 != http.StatusUnauthorized {
		t.Fatalf("a repeated nonce was accepted: %d", code4)
	}
}
