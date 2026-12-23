package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type e4Fixture struct {
	e2Fixture
	adminKey    *ecdsa.PrivateKey
	ownerKey    *ecdsa.PrivateKey
	accountUser *ecdsa.PrivateKey
	nonMu2      atomic.Int64
}

func newE4Fixture(t *testing.T) *e4Fixture {
	f := &e4Fixture{}
	f.t = t
	f.store = openTestStore(t)
	f.res = &fakeResolver{signers: map[string]common.Address{}, lease: 10 * time.Minute}
	f.owners = &e2Registry{owners: map[string]common.Address{}, errs: map[string]error{}}
	f.info = &fakeInfo{infos: map[string]*ProviderInfo{}}
	f.code = &e2Code{running: e2RunningGood(), per: map[string]appcode.Running{}}
	f.keys = map[string]*ecdsa.PrivateKey{}
	br := &Broker{
		Store: f.store, AppID: "broker-1", ChainID: 16602, Registry: "0xreg",
		Resolver: f.res, OwnerReader: f.owners, InfoClient: f.info, Accounts: &httpStubAccount{},
		Now: time.Now, Approved: e2ApprovedList(t), CodeReader: f.code,
	}
	br.SetNonces(NewAppNonceStore(f.store), NewUserNonceStore(f.store))
	f.br = br
	f.adminKey, _ = crypto.GenerateKey()
	f.ownerKey, _ = crypto.GenerateKey()
	f.accountUser, _ = crypto.GenerateKey()
	br.AdminAddresses = []common.Address{crypto.PubkeyToAddress(f.adminKey.PublicKey)}
	f.owners.owners["broker-1"] = crypto.PubkeyToAddress(f.ownerKey.PublicKey)
	return f
}

func (f *e4Fixture) e4wired(t *testing.T, appID string, admit bool, mut ...func(*Listing)) {
	t.Helper()
	f.wired(t, appID, false)
	readNow := func(l *Listing) { l.CodeReadAt = time.Now().Unix() }
	e3Insert(t, &f.e2Fixture, appID, append([]func(*Listing){readNow}, mut...)...)
	if admit {
		owner := strings.ToLower(f.owners.owners[appID].Hex())
		if applied, err := f.store.AdmitListing(context.Background(), appID, "0xadmin", owner, 1); err != nil || !applied {
			t.Fatal(applied, err)
		}
	}
}

func (f *e4Fixture) adminReq(t *testing.T, key *ecdsa.PrivateKey, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, f.signedAdminReq(t, key, method, path, body))
	return rec
}

func (f *e4Fixture) signedAdminReq(t *testing.T, key *ecdsa.PrivateKey, method, path string, body []byte) *http.Request {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	msg := map[string]any{
		"action":      method + ":" + path,
		"body_sha256": appauth.BodySum(body),
		"expires_at":  time.Now().Add(5 * time.Minute).Unix(),
		"nonce":       fmt.Sprintf("%064d", f.nonMu2.Add(1)),
		"payload":     map[string]any{},
		"provider":    strings.ToLower(f.br.SignerAddress.Hex()),
	}
	rawMsg, _ := json.Marshal(msg)
	sig, err := crypto.Sign(appauth.HashMessage(rawMsg), key)
	if err != nil {
		t.Fatal(err)
	}
	if sig[64] < 27 {
		sig[64] += 27
	}
	req, _ := http.NewRequest(method, "http://broker"+path, strings.NewReader(string(body)))
	req.Header.Set("X-Wallet-Address", strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex()))
	req.Header.Set("X-Signed-Message", base64.StdEncoding.EncodeToString(rawMsg))
	req.Header.Set("X-Wallet-Signature", hex.EncodeToString(sig))
	return req
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %s: %v", rec.Body.String(), err)
	}
	return out
}

func TestAdminWhoAsksForWhat(t *testing.T) {
	cases := []struct {
		name string
		key  func(f *e4Fixture) *ecdsa.PrivateKey
		what string
		want int
	}{
		{"owner reads", func(f *e4Fixture) *ecdsa.PrivateKey { return f.ownerKey }, "GET /v1/admin/providers", http.StatusOK},
		{"admin reads", func(f *e4Fixture) *ecdsa.PrivateKey { return f.adminKey }, "GET /v1/admin/providers", http.StatusOK},
		{"account user reads", func(f *e4Fixture) *ecdsa.PrivateKey { return f.accountUser }, "GET /v1/admin/providers", http.StatusForbidden},
		{"admin admits", func(f *e4Fixture) *ecdsa.PrivateKey { return f.adminKey }, "POST /v1/admin/providers/prov-p/admit", http.StatusOK},
		{"account user admits", func(f *e4Fixture) *ecdsa.PrivateKey { return f.accountUser }, "POST /v1/admin/providers/prov-p/admit", http.StatusForbidden},
		{"account user stops", func(f *e4Fixture) *ecdsa.PrivateKey { return f.accountUser }, "POST /v1/admin/providers/prov-p/stop", http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newE4Fixture(t)
			f.e4wired(t, "prov-p", false)
			var rec *httptest.ResponseRecorder
			if strings.HasPrefix(c.what, "GET") {
				rec = f.adminReq(t, c.key(f), http.MethodGet, "/v1/admin/providers", nil)
			} else if strings.Contains(c.what, "/admit") {
				owner := strings.ToLower(f.owners.owners["prov-p"].Hex())
				rec = f.adminReq(t, c.key(f), http.MethodPost, "/v1/admin/providers/prov-p/admit",
					[]byte(`{"owner":`+quoteJSON(owner)+`}`))
			} else {
				rec = f.adminReq(t, c.key(f), http.MethodPost, "/v1/admin/providers/prov-p/stop", []byte(`{"reason":"enough"}`))
			}
			if rec.Code != c.want {
				t.Fatalf("%s by %s: %d %s, want %d", c.what, c.name, rec.Code, rec.Body.String(), c.want)
			}
		})
	}

	f := newE4Fixture(t)
	req, _ := http.NewRequest(http.MethodGet, "/v1/admin/providers", nil)
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no signature: %d", rec.Code)
	}
}

func TestAdminAdmitWithOldOwnerIsRefused(t *testing.T) {
	f := newE4Fixture(t)
	f.e4wired(t, "prov-p", false)
	rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/prov-p/admit",
		[]byte(`{"owner":"0x1111111111111111111111111111111111111111"}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("code %d %s", rec.Code, rec.Body.String())
	}
	if body := decodeBody(t, rec); body["error"] != "owner_changed" {
		t.Fatalf("body %v", body)
	}
	l, _ := f.store.GetListing(context.Background(), "prov-p")
	if l.Admission != AdmissionPending {
		t.Fatalf("the refused admit changed the row: %s", l.Admission)
	}
}

func TestAdminAdmitTwiceIsOneDecision(t *testing.T) {
	f := newE4Fixture(t)
	f.e4wired(t, "prov-p", false)
	owner := strings.ToLower(f.owners.owners["prov-p"].Hex())
	body := []byte(`{"owner":` + quoteJSON(owner) + `}`)
	if rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/prov-p/admit", body); rec.Code != http.StatusOK {
		t.Fatalf("first admit: %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/prov-p/admit", body); rec.Code != http.StatusOK {
		t.Fatalf("second admit: %d %s", rec.Code, rec.Body.String())
	}
	ds, err := f.store.ProviderDecisions(context.Background(), "prov-p", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].Action != "admit" {
		t.Fatalf("decisions %+v, want one admit", ds)
	}
	l, _ := f.store.GetListing(context.Background(), "prov-p")
	if l.State != ListingListed {
		t.Fatalf("state %s after a good check and admit, want listed", l.State)
	}
	if !f.br.trustsApp("prov-p") {
		t.Fatal("an admitted provider with a good check is not trusted")
	}
}

func TestAdminAdmitRefusesUnapprovedCode(t *testing.T) {
	f := newE4Fixture(t)
	f.e4wired(t, "prov-p", false, func(l *Listing) {
		l.RunningCode = e3WrongRunning()
		l.CodeApproved = false
		l.CodeNote = "a start of code that is not approved"
	})
	owner := strings.ToLower(f.owners.owners["prov-p"].Hex())
	rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/prov-p/admit",
		[]byte(`{"owner":`+quoteJSON(owner)+`}`))
	if rec.Code != http.StatusConflict {
		t.Fatalf("code %d %s", rec.Code, rec.Body.String())
	}
	if body := decodeBody(t, rec); body["error"] != "code_not_approved" {
		t.Fatalf("body %v", body)
	}
}

func TestAdminAdmitAfterStopEndsIt(t *testing.T) {
	f := newE4Fixture(t)
	f.e4wired(t, "prov-p", true)
	if _, err := f.store.StopListing(context.Background(), "prov-p", "0xadmin", "enough", 2); err != nil {
		t.Fatal(err)
	}
	owner := strings.ToLower(f.owners.owners["prov-p"].Hex())
	rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/prov-p/admit",
		[]byte(`{"owner":`+quoteJSON(owner)+`}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d %s", rec.Code, rec.Body.String())
	}
	l, _ := f.store.GetListing(context.Background(), "prov-p")
	if l.Admission != AdmissionAdmitted || l.State != ListingListed {
		t.Fatalf("after admit-after-stop: %s/%s", l.Admission, l.State)
	}
}

func TestAdminStopReasonRules(t *testing.T) {
	f := newE4Fixture(t)
	f.e4wired(t, "prov-p", true)
	for i, bad := range []string{"", strings.Repeat("r", 201), "line\nbreak", "tab\there"} {
		rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/prov-p/stop",
			[]byte(`{"reason":`+quoteJSON(bad)+`}`))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad reason %d (%q): %d %s", i, bad, rec.Code, rec.Body.String())
		}
	}
	rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/prov-p/stop", []byte(`{"reason":"enough"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("good reason: %d %s", rec.Code, rec.Body.String())
	}
	l, _ := f.store.GetListing(context.Background(), "prov-p")
	if l.State != ListingStopped || l.Admission != AdmissionStopped || l.ShownNote() != "enough" {
		t.Fatalf("after stop: %s/%s note %q", l.State, l.Admission, l.ShownNote())
	}
	if f.br.trustsApp("prov-p") {
		t.Fatal("a stopped provider is still trusted")
	}
}

func TestAdminChainDownStillServesListedAdmins(t *testing.T) {
	f := newE4Fixture(t)
	f.e4wired(t, "prov-p", false)
	f.owners.errs["broker-1"] = fmt.Errorf("chain down")
	rec := f.adminReq(t, f.ownerKey, http.MethodGet, "/v1/admin/providers", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("chain-owner wallet: %d", rec.Code)
	}
	if body := decodeBody(t, rec); body["error"] != "registry_unavailable" {
		t.Fatalf("body %v", body)
	}
	rec = f.adminReq(t, f.adminKey, http.MethodGet, "/v1/admin/providers", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("an ADMIN_ADDRESSES wallet must go on: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAdminProvidersPendingFirstWithEverything(t *testing.T) {
	f := newE4Fixture(t)
	f.e4wired(t, "prov-admitted", true, func(l *Listing) { l.Payout = "0xpayout"; l.Region = "eu-west" })
	f.e4wired(t, "prov-pending", false)
	f.e4wired(t, "prov-suspended", true, func(l *Listing) { l.Suspended = true })
	rec := f.adminReq(t, f.adminKey, http.MethodGet, "/v1/admin/providers", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d %s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["admins"] == nil || body["auto_admit"] == nil || body["releases"] == nil {
		t.Fatalf("missing admins/auto_admit/releases: %v", body)
	}
	provs, _ := body["providers"].([]any)
	if len(provs) != 3 {
		t.Fatalf("%d providers, want 3", len(provs))
	}
	first := provs[0].(map[string]any)
	if first["app_id"] != "prov-pending" {
		t.Fatalf("pending must come first, got %v", first["app_id"])
	}
	second := provs[1].(map[string]any)
	if second["app_id"] != "prov-admitted" {
		t.Fatalf("order %v", provs)
	}
	for _, want := range []string{"app_id", "url", "state", "note", "owner", "payout", "region", "rate",
		"sealed_only", "code", "running_code", "other_apps", "snapshots", "first_seen_at", "last_checkin_at",
		"last_report_at", "checked_at", "open_orders", "admission", "decisions"} {
		if _, ok := second[want]; !ok {
			t.Fatalf("a provider entry lacks %q: %v", want, second)
		}
	}
	if second["state"] != string(ListingListed) || second["code"] != "provider 0.6.0" {
		t.Fatalf("entry %v", second)
	}
	if second["payout"] != "0xpayout" || second["region"] != "eu-west" {
		t.Fatalf("entry %v", second)
	}
	admission, _ := second["admission"].(map[string]any)
	if admission["state"] != string(AdmissionAdmitted) {
		t.Fatalf("admission %v", admission)
	}
	rc, _ := second["running_code"].([]any)
	if len(rc) != 1 {
		t.Fatalf("running_code %v", second["running_code"])
	}
	node, _ := rc[0].(map[string]any)
	if node["node"] != "node-1" || node["release"] != "provider 0.6.0" || node["proven"] != true {
		t.Fatalf("running_code node %v", node)
	}
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
