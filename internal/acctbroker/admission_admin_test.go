package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/ecdsa"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
)

func e1Upsert(t *testing.T, s *SQLiteStore, appID string) {
	t.Helper()
	l := &Listing{AppID: appID,
		URL:         "https://" + appID + ".example",
		Payout:      "",
		Owner:       "0xowner",
		State:       ListingPending,
		Rate:        appauth.Rate{},
		BrokerAppID: "broker",
		CreatedAt:   1,
		UpdatedAt:   1,
		Admission:   AdmissionPending}
	if err := s.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
}

func genAdminKey(t *testing.T) (*ecdsa.PrivateKey, common.Address) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return key, crypto.PubkeyToAddress(key.PublicKey)
}

type e4Fixture struct {
	e2Fixture
	adminKey    *ecdsa.PrivateKey
	ownerKey    *ecdsa.PrivateKey
	accountUser *ecdsa.PrivateKey
	nonMu2      atomic.Int64
}

type e4StopGateway struct {
	mu    sync.Mutex
	calls []b9Call
	block map[string]chan struct{}
}

func (g *e4StopGateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	g.mu.Lock()
	g.calls = append(g.calls, b9Call{listing: l, method: method, path: pathAndQuery})
	block := g.block[l.AppID]
	g.mu.Unlock()
	if block != nil {
		<-block
	}
	if l.AppID == "prov-1" && method == http.MethodPost && pathAndQuery == "/api/sandbox" {
		return http.StatusOK, []byte(`{"id":"sbx-one","cpu":2,"memory":4,"disk":10}`), nil
	}
	return http.StatusOK, []byte(`{"id":"sbx-alt","cpu":2,"memory":4,"disk":10}`), nil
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
	br := &Broker{Store: f.store,
		AppID:       "broker-1",
		Resolver:    f.res,
		OwnerReader: f.owners,
		InfoClient:  f.info,
		Accounts:    &httpStubAccount{},
		Now:         time.Now,
		Approved:    e2ApprovedList(t),
		CodeReader:  f.code}
	br.SetNonces(NewAppNonceStore(f.store), NewUserNonceStore(f.store))
	f.br = br
	f.adminKey, _ = crypto.GenerateKey()
	f.ownerKey, _ = crypto.GenerateKey()
	f.accountUser, _ = crypto.GenerateKey()
	br.AdminAddresses = []common.Address{crypto.PubkeyToAddress(f.adminKey.PublicKey)}
	f.owners.owners["broker-1"] = crypto.PubkeyToAddress(f.ownerKey.PublicKey)
	return f
}

type silentGateway struct {
	mu     sync.Mutex
	bodies []string
}

func (g *silentGateway) Forward(_ context.Context, _ *Listing, _, _ string, body, _ []byte) (int, []byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bodies = append(g.bodies, string(body))
	return 0, nil, errors.New("no answer")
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

func ordersSchema(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE orders (
		id TEXT PRIMARY KEY,
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL DEFAULT '',
		account_id TEXT NOT NULL,
		principal_id TEXT NOT NULL,
		key_id TEXT NOT NULL DEFAULT '',
		cpu INTEGER NOT NULL DEFAULT 0,
		mem_gb INTEGER NOT NULL DEFAULT 0,
		disk_gb INTEGER NOT NULL DEFAULT 0,
		cpu_ksec_micros INTEGER NOT NULL DEFAULT 0,
		mem_gb_ksec_micros INTEGER NOT NULL DEFAULT 0,
		disk_gb_kmin_micros INTEGER NOT NULL DEFAULT 0,
		state TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		opened_at INTEGER NOT NULL DEFAULT 0,
		closed_at INTEGER NOT NULL DEFAULT 0,
		stop_count INTEGER NOT NULL DEFAULT 0,
		started_at INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		return err
	}
	_, err := db.Exec(`CREATE UNIQUE INDEX orders_provider_sandbox ON orders(provider_app_id, sandbox_id) WHERE sandbox_id != ''`)
	return err
}

func realAlerter(t *testing.T) (alert.Alerter, func(kind alert.Kind) []map[string]any) {
	got := make(chan map[string]any, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		got <- m
	}))
	t.Cleanup(srv.Close)
	return alert.NewWebhook(srv.URL, "broker-1", nil, time.Hour, zap.NewNop()), func(kind alert.Kind) []map[string]any {
		all := []map[string]any{}
		for {
			select {
			case m := <-got:
				if m["kind"] == string(kind) {
					all = append(all, m)
				}
			case <-time.After(300 * time.Millisecond):
				return all
			}
		}
	}
}

type movingInfo struct {
	*e3Info
	moved func(round int64)
	round atomic.Int64
}

func (m *movingInfo) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	if strings.Contains(url, "mover") {
		m.moved(m.round.Add(1))
		return goodInfo(), nil
	}
	return m.e3Info.FetchInfo(ctx, url, pins)
}

type codeReaderFunc func() (appcode.Running, error)

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// heldLook makes the code of prov-1 due for another look, which then hangs until goOn is closed.
func heldLook(t *testing.T, f *e4Fixture) (looks, goOn chan struct{}) {
	t.Helper()
	f.e4wired(t, "prov-1", false)
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	f.br.InfoClient.(*e3Info).infos[l.URL] = goodInfo()
	f.br.checkNow(context.Background(), "prov-1", "")
	if _, err := f.store.exec(context.Background(), `UPDATE listings SET code_read_at=code_read_at-600`); err != nil {
		t.Fatal(err)
	}
	looks, goOn = make(chan struct{}), make(chan struct{})
	f.br.CodeReader = codeReaderFunc(func() (appcode.Running, error) {
		close(looks)
		<-goOn
		return e2RunningGood(), nil
	})
	return looks, goOn
}

type adminAnswer struct {
	code int
	body map[string]any
}

type changingResolver struct {
	w    *checkWorld
	pins atomic.Pointer[[]string]
}

func (r *changingResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	return common.Address{}, *r.pins.Load(), r.w.br.Now().Add(time.Hour), nil
}

// keyedInfo answers only one who expects the key of the machine at that address.
type keyedInfo struct {
	*e3Info
	keys map[string]string
}

func (k *keyedInfo) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(pins) != 1 || pins[0] != k.keys[url] {
		return nil, errors.New("another key than the pinned one")
	}
	return k.e3Info.FetchInfo(ctx, url, pins)
}

func (k *keyedInfo) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	if len(pins) != 1 || pins[0] != k.keys[url] {
		return nil, errors.New("another key than the pinned one")
	}
	return k.e3Info.FetchSnapshots(ctx, url, pins)
}

type endlessCode struct{}

type stopAfterCheck struct {
	Store
	stop func()
}

func (s *stopAfterCheck) WriteCheck(ctx context.Context, app string, version int64, w CheckWrite) (bool, error) {
	ok, err := s.Store.WriteCheck(ctx, app, version, w)
	s.stop()
	return ok, err
}

func TestAR8AdminQueriesDoNotGrowWithProviders(t *testing.T) {
	f := newE4Fixture(t)
	ar8BudgetProviders(t, &f.e2Fixture, 200)
	f.store.QueryCountReset()
	ask := func() *httptest.ResponseRecorder {
		return f.adminReq(t, f.adminKey, http.MethodGet, "/v1/admin/providers", nil)
	}
	rec := ask()
	if rec.Code != http.StatusOK {
		t.Fatalf("admin providers: %d %s", rec.Code, rec.Body.String())
	}
	big := f.store.QueryCount()
	if took := ar8Fastest(t, ask); took > 200*time.Millisecond*busyMachine*raceSlowdown {
		t.Fatalf("admin providers took %s with 200 providers", took)
	}
	var parsed struct {
		Providers []map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil || len(parsed.Providers) < 200 {
		t.Fatalf("admin providers listed %d", len(parsed.Providers))
	}

	small := newE4Fixture(t)
	ar8BudgetProviders(t, &small.e2Fixture, 10)
	small.store.QueryCountReset()
	recSmall := small.adminReq(t, small.adminKey, http.MethodGet, "/v1/admin/providers", nil)
	if recSmall.Code != http.StatusOK {
		t.Fatalf("small admin providers: %d", recSmall.Code)
	}
	if n := small.store.QueryCount(); n != big {
		t.Fatalf("admin providers used %d queries with 10 providers and %d with 200", n, big)
	}
}

func (f *e4Fixture) e4wired(t *testing.T, appID string, admit bool, mut ...func(*Listing)) {
	t.Helper()
	f.wired(t, appID, false)
	readNow := func(l *Listing) { l.CodeReadAt = time.Now().Unix() }
	e3Insert(t, &f.e2Fixture, appID, append([]func(*Listing){readNow}, mut...)...)
	if admit {
		owner := strings.ToLower(f.owners.owners[appID].Hex())
		letIn(t, f.store, appID, owner, 1)
	}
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

func (f codeReaderFunc) RunningCode(context.Context, string) (appcode.Running, error) { return f() }

func (endlessCode) RunningCode(ctx context.Context, _ string) (appcode.Running, error) {
	<-ctx.Done()
	return appcode.Running{}, ctx.Err()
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

func (g *e4StopGateway) createsTo(appID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c.method == http.MethodPost && c.path == "/api/sandbox" && c.listing.AppID == appID {
			n++
		}
	}
	return n
}

func TestAdminStopEndsNewOrdersDuringACreate(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	adminKey, adminAddr := genAdminKey(t)
	f.br.AdminAddresses = []common.Address{adminAddr}
	gw := &e4StopGateway{block: map[string]chan struct{}{}}
	release := make(chan struct{})
	gw.block["prov-1"] = release
	f.br.ProviderGateway = gw

	createDone := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
		createDone <- code
	}()
	deadline := time.Now().Add(5 * time.Second)
	for gw.createsTo("prov-1") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if gw.createsTo("prov-1") == 0 {
		t.Fatal("the create never reached the first provider")
	}

	stopHdr := f.signUserReq(t, http.MethodPost, "/v1/admin/providers/prov-1/stop", []byte(`{"reason":"hold on"}`), adminKey)
	code, body := f.call(t, http.MethodPost, "/v1/admin/providers/prov-1/stop", []byte(`{"reason":"hold on"}`), stopHdr)
	if code != http.StatusOK {
		t.Fatalf("the stop was answered %d %s", code, body)
	}

	close(release)
	select {
	case code := <-createDone:
		if code != http.StatusOK {
			t.Fatalf("the create ended %d instead of moving to the other provider", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the create never ended")
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if len(orders) != 1 {
		t.Fatalf("%d open orders", len(orders))
	}
	if orders[0].ProviderAppID != "prov-2" {
		t.Fatalf("the order was placed at %s after the stop was answered", orders[0].ProviderAppID)
	}
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil || l.State != ListingStopped {
		t.Fatalf("prov-1 state after stop: %v %s", err, l.State)
	}
}

func TestAShorterListAtTheStartTellsTheAdmin(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.br.Approved = &appcode.List{}
	for range 2 {
		if err := w.br.RejudgeStoredCode(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := w.alerts.count(alert.KindListingSuspended); n != 1 || w.row(t, "prov-1").State != ListingSuspended {
		t.Fatalf("%d alerts, want 1", n)
	}
}
