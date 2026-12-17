package proxy

import (
	"context"
	crand "crypto/rand"
	"crypto/ecdsa"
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
	r        *gin.Engine
	rdb      *redis.Client
	store    *grants.Store
	clock    *time.Time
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
	for i := range sbs {
		_ = sbs[i]
	}
	srv, _ := mockDaytona(t, sbs)
	dtona := daytona.NewClient(srv.URL, "key")

	env := &grantsEnv{
		rdb:      rdb,
		store:    store,
		clock:    clock,
		sandboxes: &sbs,
		owner:    ownerKey,
		grantee:  genKey(t),
		stranger: genKey(t),
		ack:      &recordingAck{},
		bal:      &recordingBal{bal: big.NewInt(1_000_000)},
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

func signAs(t *testing.T, key *ecdsa.PrivateKey, action, resourceID string, payload json.RawMessage, provider string) (msg, sig, addr string) {
	t.Helper()
	nonce := make([]byte, 16)
	if _, err := crand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	sr := auth.SignedRequest{
		Action:     action,
		ExpiresAt:  time.Now().Add(3 * time.Minute).Unix(),
		Nonce:      hex.EncodeToString(nonce),
		Payload:    payload,
		Provider:   provider,
		ResourceID: resourceID,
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

func (e *grantsEnv) do(t *testing.T, method, path string, key *ecdsa.PrivateKey, action, resourceID string, payload json.RawMessage, body string, provider string) *httptest.ResponseRecorder {
	t.Helper()
	msg, sig, addr := signAs(t, key, action, resourceID, payload, provider)
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("X-Wallet-Address", addr)
	req.Header.Set("X-Signed-Message", msg)
	req.Header.Set("X-Wallet-Signature", sig)
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

func (e *grantsEnv) createGrant(t *testing.T, key *ecdsa.PrivateKey, grantee string, actions []string, validUntil int64) *httptest.ResponseRecorder {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"actions": actions, "valid_until": validUntil})
	return e.do(t, http.MethodPost, "/api/grants", key, "grant", grantee, payload, string(payload), testProvider)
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
	return e.do(t, http.MethodPost, "/api/sandbox/"+id+"/start", key, "start", id, json.RawMessage(`{}`), "", testProvider)
}

func (e *grantsEnv) stopAs(t *testing.T, key *ecdsa.PrivateKey, id string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodPost, "/api/sandbox/"+id+"/stop", key, "stop", id, json.RawMessage(`{}`), "", testProvider)
}

func (e *grantsEnv) revoke(t *testing.T, key *ecdsa.PrivateKey, grantee, signedResource string) *httptest.ResponseRecorder {
	t.Helper()
	return e.do(t, http.MethodDelete, "/api/grants/"+grantee, key, "revoke-grant", signedResource, json.RawMessage(`{}`), "", testProvider)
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

	payload, _ := json.Marshal(map[string]any{"actions": []string{"start", "stop"}, "valid_until": 0})

	t.Run("wrong signed action", func(t *testing.T) {
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "start", grantee, payload, "", testProvider)
		wantStatus(t, "wrong action", w, http.StatusUnauthorized)
	})
	t.Run("empty provider", func(t *testing.T) {
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "grant", grantee, payload, "", "")
		wantStatus(t, "empty provider", w, http.StatusUnauthorized)
	})
	t.Run("resource_id not an address", func(t *testing.T) {
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "grant", "not-an-address", payload, "", testProvider)
		wantStatus(t, "not an address", w, http.StatusBadRequest)
	})
	t.Run("grantee is the signer", func(t *testing.T) {
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "grant", owner, payload, "", testProvider)
		wantStatus(t, "self grant", w, http.StatusBadRequest)
	})
	t.Run("zero address grantee", func(t *testing.T) {
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "grant", "0x0000000000000000000000000000000000000000", payload, "", testProvider)
		wantStatus(t, "zero address", w, http.StatusBadRequest)
	})
	t.Run("action delete", func(t *testing.T) {
		p, _ := json.Marshal(map[string]any{"actions": []string{"delete"}, "valid_until": 0})
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "grant", grantee, p, string(p), testProvider)
		wantStatus(t, "delete action", w, http.StatusBadRequest)
	})
	t.Run("duplicate actions", func(t *testing.T) {
		p, _ := json.Marshal(map[string]any{"actions": []string{"start", "start"}, "valid_until": 0})
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "grant", grantee, p, string(p), testProvider)
		wantStatus(t, "duplicate actions", w, http.StatusBadRequest)
	})
	t.Run("valid_until in the past", func(t *testing.T) {
		p, _ := json.Marshal(map[string]any{"actions": []string{"start"}, "valid_until": e.clock.Unix() - 10})
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "grant", grantee, p, string(p), testProvider)
		wantStatus(t, "past valid_until", w, http.StatusBadRequest)
	})
	t.Run("unknown payload field", func(t *testing.T) {
		p, _ := json.Marshal(map[string]any{"actions": []string{"start"}, "valid_until": 0, "extra": true})
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "grant", grantee, p, string(p), testProvider)
		wantStatus(t, "unknown field", w, http.StatusBadRequest)
	})
	t.Run("unsigned http body ignored", func(t *testing.T) {
		signed, _ := json.Marshal(map[string]any{"actions": []string{"start"}, "valid_until": 0})
		lying := `{"actions":["stop"],"valid_until":0}`
		w := e.do(t, http.MethodPost, "/api/grants", e.owner, "grant", grantee, signed, lying, testProvider)
		wantStatus(t, "lying body", w, http.StatusOK)
		var g grants.Grant
		json.Unmarshal(w.Body.Bytes(), &g)
		if len(g.Actions) != 1 || g.Actions[0] != "start" {
			t.Errorf("grant must match the signed payload, got %+v", g)
		}
	})
}

func TestRevokeGrantRefusals(t *testing.T) {
	e := newGrantsEnv(t)
	grantee := strings.ToLower(addrOf(e.grantee))

	w := e.revoke(t, e.owner, grantee, strings.ToLower(addrOf(e.stranger)))
	wantStatus(t, "resource_id mismatch", w, http.StatusUnauthorized)

	w = e.do(t, http.MethodDelete, "/api/grants/"+grantee, e.owner, "grant", grantee, json.RawMessage(`{}`), "", testProvider)
	wantStatus(t, "wrong signed action", w, http.StatusUnauthorized)
}

func TestGrantDoesNotReachOtherRoutes(t *testing.T) {
	e := newGrantsEnv(t)
	if w := e.createGrant(t, e.owner, addrOf(e.grantee), []string{"start", "stop"}, 0); w.Code != http.StatusOK {
		t.Fatalf("create grant: %d %s", w.Code, w.Body.String())
	}

	w := e.do(t, http.MethodDelete, "/api/sandbox/"+sandboxID, e.grantee, "delete", sandboxID, json.RawMessage(`{}`), "", testProvider)
	wantStatus(t, "delete", w, http.StatusForbidden)

	w = e.do(t, http.MethodPost, "/api/sandbox/"+sandboxID+"/ssh-access", e.grantee, "ssh-access", sandboxID, json.RawMessage(`{}`), "", testProvider)
	wantStatus(t, "ssh-access", w, http.StatusForbidden)

	w = e.do(t, http.MethodPost, "/api/toolbox/"+sandboxID+"/toolbox/process/execute", e.grantee, "toolbox", sandboxID, json.RawMessage(`{}`), `{"command":"ls"}`, testProvider)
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

	w := e.do(t, http.MethodGet, "/api/grants", e.owner, "list-grants", "", json.RawMessage(`{}`), "", testProvider)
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
