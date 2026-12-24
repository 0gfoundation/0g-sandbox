package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func g2SignWithProvider(t *testing.T, f *userFixture, method, path string, body []byte, key *ecdsa.PrivateKey, resourceID string, payload any, provider string) map[string]string {
	t.Helper()
	hdr := g2Sign(t, f, method, path, body, key, resourceID, payload)
	var msg map[string]json.RawMessage
	decoded, _ := base64.StdEncoding.DecodeString(hdr["X-Signed-Message"])
	json.Unmarshal(decoded, &msg)
	msg["provider"] = json.RawMessage(`"` + provider + `"`)
	raw, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(raw), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	hdr["X-Signed-Message"] = base64.StdEncoding.EncodeToString(raw)
	hdr["X-Wallet-Signature"] = hex.EncodeToString(sig)
	return hdr
}

func gMatrixGranteeWithSandbox(t *testing.T, actions ...string) (*userFixture, *ecdsa.PrivateKey, string) {
	f, appKey, _ := g3GranteeFixture(t, actions...)
	sbx := g4GranteeCreate(t, f, appKey)
	return f, appKey, sbx
}

func TestGMatrixWhoPaysTheChargeOfTheNextPass(t *testing.T) {
	f, appKey, appAddr := g3GranteeFixture(t, "create")
	_ = appAddr
	path := "/api/sandbox?on_behalf_of=" + f.addr
	body := createBody(f, nil)
	hdr := g2Sign(t, f, http.MethodPost, path, body, appKey, "", nil)
	code, resp := g2Call(t, f, http.MethodPost, path, body, hdr)
	if code != http.StatusOK {
		t.Fatalf("grantee create: %d %s", code, resp)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	o := orders[len(orders)-1]
	ordered := f.br.Now()
	f.br.Now = func() time.Time { return ordered.Add(time.Minute) }
	rep := map[string]any{
		"window_start": f.br.Now().Unix() - 60,
		"window_end":   f.br.Now().Unix(),
		"items": []map[string]any{{
			"sandbox_id": o.SandboxID, "order_id": o.ID, "account_id": o.AccountID,
			"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 45, "present": true, "closed": false,
		}},
	}
	raw, _ := json.Marshal(rep)
	c2, _, answers, i2, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || c2 != http.StatusOK {
		t.Fatalf("usage %d %v %v", c2, answers, err)
	}
	if len(i2) != 3 {
		t.Fatalf("items %v", i2)
	}
	for _, it := range i2 {
		if it.KeyID != f.addr || it.PrincipalID != "pr-1" || it.AccountID != "acc-1" {
			t.Fatalf("the minute is charged to %+v", it)
		}
	}
	if o.OrderedBy != appAddr || o.OrderedByApp != "attestor" || o.ForKey != f.addr {
		t.Fatalf("the order lost its orderer: %+v", o)
	}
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

func TestGMatrixAnOrderTheReaperSettlesStillBelongsToTheApp(t *testing.T) {
	f, appKey, appAddr := g3GranteeFixture(t, "create")
	_ = appAddr
	now := f.br.Now().Unix()
	appSigner := strings.ToLower(crypto.PubkeyToAddress(appKey.PublicKey).Hex())
	order := &Order{ID: "ord-reap", ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr,
		CPU: 2, MemGB: 4, DiskGB: 10, Rate: f.prov1.rate, State: OrderPlacing,
		CreatedAt: now - 1200, UpdatedAt: now - 1200, OrderedBy: appSigner, OrderedByApp: "attestor", ForKey: f.addr}
	heldUntil := now + 120
	forward := []byte(`{"snapshot":"agentdna-base","name":"agent-1"}`)
	payload, _ := json.Marshal(map[string]any{"account_id": "acc-1", "principal_id": "pr-1", "key_id": f.addr, "order_id": "ord-reap", "rate": f.prov1.rate})
	if err := f.store.PlaceOrder(context.Background(), order, heldUntil, now-1200, forward, payload); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderOpen(context.Background(), "ord-reap", "sbx-reaped", 2, 4, 10, f.prov1.rate, f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	listPath := "/api/sandbox?on_behalf_of=" + f.addr
	hdrList := g2Sign(t, f, http.MethodGet, listPath, nil, appKey, "", nil)
	code, resp := g2Call(t, f, http.MethodGet, listPath, nil, hdrList)
	if code != http.StatusOK || !strings.Contains(string(resp), "sbx-reaped") || !strings.Contains(string(resp), "ordered_by") {
		t.Fatalf("the grantee does not see what was settled for it: %d %s", code, resp)
	}
	hdrDel := g2Sign(t, f, http.MethodDelete, "/api/sandbox/sbx-reaped", nil, appKey, "", nil)
	code2, resp2 := g2Call(t, f, http.MethodDelete, "/api/sandbox/sbx-reaped", nil, hdrDel)
	if code2 != http.StatusOK && code2 != http.StatusAccepted {
		t.Fatalf("the grantee cannot delete what it ordered: %d %s", code2, resp2)
	}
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
