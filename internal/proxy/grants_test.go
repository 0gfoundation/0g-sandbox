package proxy

import (
	"context"
	"crypto/ecdsa"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/grants"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

const testProvider = "0x0000000000000000000000000000000000000pr1"

const sandboxID = "sb-grants"

type recordingAck struct{ addrs []common.Address }

func (r *recordingAck) IsAcknowledged(_ context.Context, addr common.Address) (bool, error) {
	r.addrs = append(r.addrs, addr)
	return true, nil
}

type recordingBal struct {
	addrs []common.Address
	bal   *big.Int
}

func (r *recordingBal) GetBalance(_ context.Context, user, _ common.Address) (*big.Int, error) {
	r.addrs = append(r.addrs, user)
	return r.bal, nil
}

type grantsEnv struct {
	r         *gin.Engine
	rdb       *redis.Client
	store     *grants.Store
	clock     *time.Time
	sandboxes *[]daytona.Sandbox
	owner     *ecdsa.PrivateKey
	grantee   *ecdsa.PrivateKey
	stranger  *ecdsa.PrivateKey
	ack       *recordingAck
	bal       *recordingBal
}

func addrOf(k *ecdsa.PrivateKey) string { return crypto.PubkeyToAddress(k.PublicKey).Hex() }

func genKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func newGrantsEnv(t *testing.T, extraSandboxes ...daytona.Sandbox) *grantsEnv {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	now := time.Now()
	clock := &now
	store := &grants.Store{RDB: rdb, Now: func() time.Time { return *clock }}

	sbs := append([]daytona.Sandbox{}, extraSandboxes...)
	ownerKey := genKey(t)
	sbs = append(sbs, daytona.Sandbox{
		ID:     sandboxID,
		State:  "stopped",
		CPU:    1,
		Memory: 2,
		Labels: map[string]string{ownerLabel: addrOf(ownerKey)},
	})
	srv, _ := mockDaytona(t, sbs)
	dtona := daytona.NewClient(srv.URL, "key")

	env := &grantsEnv{
		rdb:       rdb,
		store:     store,
		clock:     clock,
		sandboxes: &sbs,
		owner:     ownerKey,
		grantee:   genKey(t),
		stranger:  genKey(t),
		ack:       &recordingAck{},
		bal:       &recordingBal{bal: big.NewInt(1_000_000)},
	}

	r := gin.New()
	apiPublic := r.Group("/api")
	api := r.Group("/api", auth.MiddlewareWithOptions(rdb, auth.Options{ProviderAddress: testProvider}))
	h := NewHandler(dtona, &mockBilling{}, env.bal, env.ack, nil,
		big.NewInt(1), new(big.Int), new(big.Int), new(big.Int), "0xPROV",
		nil, "", rdb, zap.NewNop(), "", nil, nil, 60)
	h.Grants = store
	h.Register(api)
	h.RegisterPublic(apiPublic)
	env.r = r
	return env
}

// signAs signs sr as key, with a fresh nonce and expiry, and returns the
// three auth header values.
func signAs(t *testing.T, key *ecdsa.PrivateKey, sr auth.SignedRequest) (msg, sig, addr string) {
	t.Helper()
	nonce := make([]byte, 16)
	if _, err := crand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	sr.ExpiresAt = time.Now().Add(3 * time.Minute).Unix()
	sr.Nonce = hex.EncodeToString(nonce)
	if sr.Payload == nil {
		sr.Payload = json.RawMessage(`{}`)
	}
	msgBytes, err := json.Marshal(sr)
	if err != nil {
		t.Fatal(err)
	}
	hash := auth.HashMessage(msgBytes)
	sigBytes, err := crypto.Sign(hash, key)
	if err != nil {
		t.Fatal(err)
	}
	sigBytes[64] += 27
	return base64.StdEncoding.EncodeToString(msgBytes),
		"0x" + hex.EncodeToString(sigBytes),
		crypto.PubkeyToAddress(key.PublicKey).Hex()
}

// bound returns the fields that bind a message to one request, as every
// first-party client signs them: action METHOD:path and body_sha256.
func bound(method, path, body string) auth.SignedRequest {
	sum := sha256.Sum256([]byte(body))
	return auth.SignedRequest{Action: method + ":" + path, BodySHA256: "0x" + hex.EncodeToString(sum[:])}
}

// send sends method path with body, authenticated by sr signed as key.
func (e *grantsEnv) send(t *testing.T, method, path, body string, key *ecdsa.PrivateKey, sr auth.SignedRequest) *httptest.ResponseRecorder {
	t.Helper()
	msg, sig, addr := signAs(t, key, sr)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Wallet-Address", addr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

// do sends a request-bound request, the way the CLI, SDK and web clients do.
func (e *grantsEnv) do(t *testing.T, method, path string, key *ecdsa.PrivateKey, resourceID, body, provider string) *httptest.ResponseRecorder {
	t.Helper()
	sr := bound(method, path, body)
	sr.ResourceID = resourceID
	sr.Provider = provider
	return e.send(t, method, path, body, key, sr)
}

func grantBody(actions []string, validUntil int64) string {
	b, _ := json.Marshal(map[string]any{"actions": actions, "valid_until": validUntil})
	return string(b)
}

func (e *grantsEnv) createGrant(t *testing.T, key *ecdsa.PrivateKey, grantee string, actions []string, validUntil int64) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodPost, "/api/grants", key, grantee, grantBody(actions, validUntil), testProvider)
}

func (e *grantsEnv) lookup(t *testing.T, owner, grantee string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/grants/"+owner+"/"+grantee, nil)
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

func (e *grantsEnv) startAs(t *testing.T, key *ecdsa.PrivateKey, id string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodPost, "/api/sandbox/"+id+"/start", key, id, "", testProvider)
}

func (e *grantsEnv) stopAs(t *testing.T, key *ecdsa.PrivateKey, id string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodPost, "/api/sandbox/"+id+"/stop", key, id, "", testProvider)
}

func (e *grantsEnv) revoke(t *testing.T, key *ecdsa.PrivateKey, grantee, signedResource string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodDelete, "/api/grants/"+grantee, key, signedResource, "", testProvider)
}

func wantStatus(t *testing.T, name string, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Errorf("%s: expected %d, got %d: %s", name, code, w.Code, w.Body.String())
	}
}

func TestOwnerCreatesGrantAndPublicLookupReturnsIt(t *testing.T) {
	e := newGrantsEnv(t)
	w := e.createGrant(t, e.owner, addrOf(e.grantee), []string{"start", "stop"}, 0)
	wantStatus(t, "create", w, http.StatusOK)

	var g grants.Grant
	if err := json.Unmarshal(w.Body.Bytes(), &g); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(g.Owner, addrOf(e.owner)) || !strings.EqualFold(g.Grantee, addrOf(e.grantee)) {
		t.Errorf("grant fields: %+v", g)
	}
	if len(g.Actions) != 2 || g.ValidUntil != 0 || g.CreatedAt == 0 {
		t.Errorf("grant fields: %+v", g)
	}

	lw := e.lookup(t, strings.ToLower(addrOf(e.owner)), strings.ToLower(addrOf(e.grantee)))
	wantStatus(t, "lookup", lw, http.StatusOK)
	var lg grants.Grant
	if err := json.Unmarshal(lw.Body.Bytes(), &lg); err != nil {
		t.Fatal(err)
	}
	if lg.Grantee != strings.ToLower(addrOf(e.grantee)) || len(lg.Actions) != 2 || lg.ValidUntil != 0 || lg.CreatedAt != g.CreatedAt {
		t.Errorf("lookup mismatch: %+v vs %+v", lg, g)
	}
}

func TestGranteeStartsOwnerSandboxAsOwner(t *testing.T) {
	e := newGrantsEnv(t)
	if w := e.createGrant(t, e.owner, addrOf(e.grantee), []string{"start", "stop"}, 0); w.Code != http.StatusOK {
		t.Fatalf("create grant: %d %s", w.Code, w.Body.String())
	}

	w := e.startAs(t, e.grantee, sandboxID)
	wantStatus(t, "grantee start", w, http.StatusOK)

	if len(e.ack.addrs) == 0 || e.ack.addrs[len(e.ack.addrs)-1] != common.HexToAddress(addrOf(e.owner)) {
		t.Errorf("ack check must see the owner, got %v", e.ack.addrs)
	}
	if len(e.bal.addrs) == 0 || e.bal.addrs[len(e.bal.addrs)-1] != common.HexToAddress(addrOf(e.owner)) {
		t.Errorf("balance check must see the owner, got %v", e.bal.addrs)
	}
}

func TestGranteeStopsOwnerSandbox(t *testing.T) {
	e := newGrantsEnv(t)
	if w := e.createGrant(t, e.owner, addrOf(e.grantee), []string{"start", "stop"}, 0); w.Code != http.StatusOK {
		t.Fatalf("create grant: %d %s", w.Code, w.Body.String())
	}

	w := e.stopAs(t, e.grantee, sandboxID)
	wantStatus(t, "grantee stop", w, http.StatusOK)
}

func TestGranteeWithoutGrantIsForbidden(t *testing.T) {
	e := newGrantsEnv(t)
	wantStatus(t, "no grant start", e.startAs(t, e.grantee, sandboxID), http.StatusForbidden)
	wantStatus(t, "no grant stop", e.stopAs(t, e.grantee, sandboxID), http.StatusForbidden)
}

func TestStopOnlyGrantRefusesStart(t *testing.T) {
	e := newGrantsEnv(t)
	if w := e.createGrant(t, e.owner, addrOf(e.grantee), []string{"stop"}, 0); w.Code != http.StatusOK {
		t.Fatalf("create grant: %d %s", w.Code, w.Body.String())
	}
	wantStatus(t, "start with stop-only grant", e.startAs(t, e.grantee, sandboxID), http.StatusForbidden)
	wantStatus(t, "stop with stop-only grant", e.stopAs(t, e.grantee, sandboxID), http.StatusOK)
}

func TestExpiredGrantRefusesStartAndLookup(t *testing.T) {
	e := newGrantsEnv(t)
	validUntil := e.clock.Unix() + 5
	if w := e.createGrant(t, e.owner, addrOf(e.grantee), []string{"start", "stop"}, validUntil); w.Code != http.StatusOK {
		t.Fatalf("create grant: %d %s", w.Code, w.Body.String())
	}
	*e.clock = time.Unix(validUntil, 0)

	wantStatus(t, "start on expired grant", e.startAs(t, e.grantee, sandboxID), http.StatusForbidden)
	wantStatus(t, "lookup of expired grant", e.lookup(t, strings.ToLower(addrOf(e.owner)), strings.ToLower(addrOf(e.grantee))), http.StatusNotFound)
}

func TestRevokedGrantRefusesStartLookupAndReRevoke(t *testing.T) {
	e := newGrantsEnv(t)
	grantee := strings.ToLower(addrOf(e.grantee))
	if w := e.createGrant(t, e.owner, grantee, []string{"start", "stop"}, 0); w.Code != http.StatusOK {
		t.Fatalf("create grant: %d %s", w.Code, w.Body.String())
	}

	w := e.revoke(t, e.owner, grantee, grantee)
	wantStatus(t, "revoke", w, http.StatusOK)
	var resp struct {
		Revoked bool `json:"revoked"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	if !resp.Revoked {
		t.Errorf("first revoke must report revoked=true: %s", w.Body.String())
	}

	wantStatus(t, "start after revoke", e.startAs(t, e.grantee, sandboxID), http.StatusForbidden)
	wantStatus(t, "lookup after revoke", e.lookup(t, strings.ToLower(addrOf(e.owner)), grantee), http.StatusNotFound)

	again := e.revoke(t, e.owner, grantee, grantee)
	wantStatus(t, "revoke again", again, http.StatusOK)
	json.Unmarshal(again.Body.Bytes(), &resp)
	if resp.Revoked {
		t.Errorf("second revoke must report revoked=false: %s", again.Body.String())
	}
}

func TestCreateGrantRefusals(t *testing.T) {
	e := newGrantsEnv(t)
	owner := addrOf(e.owner)
	grantee := addrOf(e.grantee)

	body := grantBody([]string{"start", "stop"}, 0)
	post := func(t *testing.T, resourceID, body, provider string) *httptest.ResponseRecorder {
		t.Helper()
		return e.do(t, http.MethodPost, "/api/grants", e.owner, resourceID, body, provider)
	}

	t.Run("legacy message without request binding", func(t *testing.T) {
		w := e.send(t, http.MethodPost, "/api/grants", body, e.owner, auth.SignedRequest{
			Action: "grant", Payload: json.RawMessage(body), Provider: testProvider, ResourceID: grantee,
		})
		wantStatus(t, "unbound", w, http.StatusUnauthorized)
	})
	t.Run("message bound to another request", func(t *testing.T) {
		sr := bound(http.MethodPost, "/api/sandbox", body)
		sr.Provider, sr.ResourceID = testProvider, grantee
		wantStatus(t, "other request", e.send(t, http.MethodPost, "/api/grants", body, e.owner, sr), http.StatusUnauthorized)
	})
	t.Run("empty provider", func(t *testing.T) {
		wantStatus(t, "empty provider", post(t, grantee, body, ""), http.StatusUnauthorized)
	})
	t.Run("resource_id not an address", func(t *testing.T) {
		wantStatus(t, "not an address", post(t, "not-an-address", body, testProvider), http.StatusBadRequest)
	})
	t.Run("grantee is the signer", func(t *testing.T) {
		wantStatus(t, "self grant", post(t, owner, body, testProvider), http.StatusBadRequest)
	})
	t.Run("zero address grantee", func(t *testing.T) {
		wantStatus(t, "zero address", post(t, "0x0000000000000000000000000000000000000000", body, testProvider), http.StatusBadRequest)
	})
	t.Run("action delete", func(t *testing.T) {
		wantStatus(t, "delete action", post(t, grantee, grantBody([]string{"delete"}, 0), testProvider), http.StatusBadRequest)
	})
	t.Run("duplicate actions", func(t *testing.T) {
		wantStatus(t, "duplicate actions", post(t, grantee, grantBody([]string{"start", "start"}, 0), testProvider), http.StatusBadRequest)
	})
	t.Run("valid_until in the past", func(t *testing.T) {
		wantStatus(t, "past valid_until", post(t, grantee, grantBody([]string{"start"}, e.clock.Unix()-10), testProvider), http.StatusBadRequest)
	})
	t.Run("unknown payload field", func(t *testing.T) {
		wantStatus(t, "unknown field", post(t, grantee, `{"actions":["start"],"valid_until":0,"extra":true}`, testProvider), http.StatusBadRequest)
	})
	t.Run("data after the grant object", func(t *testing.T) {
		wantStatus(t, "trailing data", post(t, grantee, body+" trailing", testProvider), http.StatusBadRequest)
	})
	t.Run("body other than the signed one", func(t *testing.T) {
		sr := bound(http.MethodPost, "/api/grants", grantBody([]string{"stop"}, 0))
		sr.Provider, sr.ResourceID = testProvider, grantee
		w := e.send(t, http.MethodPost, "/api/grants", body, e.owner, sr)
		wantStatus(t, "swapped body", w, http.StatusUnauthorized)
		wantStatus(t, "nothing stored", e.lookup(t, strings.ToLower(owner), strings.ToLower(grantee)), http.StatusNotFound)
	})
}

func TestRevokeGrantRefusals(t *testing.T) {
	e := newGrantsEnv(t)
	grantee := strings.ToLower(addrOf(e.grantee))

	w := e.revoke(t, e.owner, grantee, strings.ToLower(addrOf(e.stranger)))
	wantStatus(t, "resource_id mismatch", w, http.StatusUnauthorized)

	w = e.send(t, http.MethodDelete, "/api/grants/"+grantee, "", e.owner, auth.SignedRequest{
		Action: "revoke-grant", Provider: testProvider, ResourceID: grantee,
	})
	wantStatus(t, "legacy message without request binding", w, http.StatusUnauthorized)
}

func TestGrantDoesNotReachOtherRoutes(t *testing.T) {
	e := newGrantsEnv(t)
	if w := e.createGrant(t, e.owner, addrOf(e.grantee), []string{"start", "stop"}, 0); w.Code != http.StatusOK {
		t.Fatalf("create grant: %d %s", w.Code, w.Body.String())
	}

	w := e.do(t, http.MethodDelete, "/api/sandbox/"+sandboxID, e.grantee, sandboxID, "", testProvider)
	wantStatus(t, "delete", w, http.StatusForbidden)

	w = e.do(t, http.MethodPost, "/api/sandbox/"+sandboxID+"/ssh-access", e.grantee, sandboxID, "", testProvider)
	wantStatus(t, "ssh-access", w, http.StatusForbidden)

	w = e.do(t, http.MethodPost, "/api/toolbox/"+sandboxID+"/toolbox/process/execute", e.grantee, sandboxID, `{"command":"ls"}`, testProvider)
	wantStatus(t, "toolbox", w, http.StatusForbidden)
}

func TestGrantDoesNotCrossOwners(t *testing.T) {
	ownerB := genKey(t)
	sbB := daytona.Sandbox{ID: "sb-owner-b", State: "stopped", Labels: map[string]string{ownerLabel: addrOf(ownerB)}}
	e := newGrantsEnv(t, sbB)
	if w := e.createGrant(t, e.owner, addrOf(e.grantee), []string{"start", "stop"}, 0); w.Code != http.StatusOK {
		t.Fatalf("create grant: %d %s", w.Code, w.Body.String())
	}
	wantStatus(t, "start owner B's sandbox", e.startAs(t, e.grantee, "sb-owner-b"), http.StatusForbidden)
}

func TestListGrantsOnlyOwnAndUnexpired(t *testing.T) {
	e := newGrantsEnv(t)
	other := genKey(t)
	if w := e.createGrant(t, e.owner, addrOf(e.grantee), []string{"start"}, 0); w.Code != http.StatusOK {
		t.Fatalf("create grant 1: %d", w.Code)
	}
	expiring := e.clock.Unix() + 5
	if w := e.createGrant(t, e.owner, addrOf(e.stranger), []string{"stop"}, expiring); w.Code != http.StatusOK {
		t.Fatalf("create grant 2: %d", w.Code)
	}
	if w := e.createGrant(t, other, addrOf(e.grantee), []string{"stop"}, 0); w.Code != http.StatusOK {
		t.Fatalf("create grant 3: %d", w.Code)
	}
	*e.clock = time.Unix(expiring, 0)

	w := e.do(t, http.MethodGet, "/api/grants", e.owner, "", "", testProvider)
	wantStatus(t, "list", w, http.StatusOK)
	var resp struct {
		Grants []grants.Grant `json:"grants"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Grants) != 1 {
		t.Fatalf("expected only the signer's unexpired grant, got %+v", resp.Grants)
	}
	g := resp.Grants[0]
	if !strings.EqualFold(g.Grantee, addrOf(e.grantee)) {
		t.Errorf("wrong grant listed: %+v", g)
	}
}

func TestNoRegressionsOnStartStop(t *testing.T) {
	e := newGrantsEnv(t)
	wantStatus(t, "owner start", e.startAs(t, e.owner, sandboxID), http.StatusOK)

	admin := genKey(t)
	adminAddr := addrOf(admin)
	r := gin.New()
	api := r.Group("/api", func(c *gin.Context) { c.Set("wallet_address", adminAddr); c.Next() })
	h := NewHandler(daytona.NewClient(mockDaytonaAdmin(t, addrOf(e.owner)).URL, "key"), &mockBilling{}, nil, nil, nil,
		nil, nil, nil, nil, "0xPROV", []string{strings.ToLower(adminAddr)}, "", e.rdb, zap.NewNop(), "", nil, nil, 60)
	h.Grants = e.store
	h.Register(api)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/sandbox/"+sandboxID+"/stop", nil))
	wantStatus(t, "admin stop", w, http.StatusOK)

	wantStatus(t, "stranger start", e.startAs(t, e.stranger, sandboxID), http.StatusForbidden)
}

func mockDaytonaAdmin(t *testing.T, ownerAddr string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/sandbox/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(daytona.Sandbox{ID: sandboxID, State: "started", Labels: map[string]string{ownerLabel: ownerAddr}}) //nolint:errcheck
	})
	mux.HandleFunc("/api/sandbox/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}
