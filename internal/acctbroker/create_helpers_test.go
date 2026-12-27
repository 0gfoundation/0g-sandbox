package acctbroker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"crypto/ecdsa"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap/zaptest/observer"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
)

const r7DaytonaSandbox = `{"id":"sbx-1","name":"agent-7","state":"started","labels":{"daytona-owner":"acct:acc-1","0g-sealed":"true"},"cpu":2,"memory":4,"disk":10,"snapshot":"agentdna-base"}`

const b12TriedAgain = "tried-again"

const b12Abandoned = "abandoned"

type q1HangupStore struct {
	Store
	before func()
}

func readFileBytes(p string) ([]byte, error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return raw, nil
}

var ar3Image = "sha256:" + strings.Repeat("aa", 32)

const b12AbandonedWithDelete = "abandoned-with-delete"

func b6TryProviders(t *testing.T, script func(c b9Call) (int, []byte, error)) (int, map[string]any, string) {
	t.Helper()
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{}
	gw.script = script
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	return code, parsed, string(body)
}

func r6SetSnaps(t *testing.T, p *fakeProviderServer, raw string) {
	t.Helper()
	p.snapshots.Store(raw)
}

func r7bCreatePaddedTo(base map[string]any, total int64) []byte {
	mutated := map[string]any{}
	for k, v := range base {
		mutated[k] = v
	}
	env := map[string]any{"PAD": strings.Repeat("p", 1)}
	mutated["env"] = env
	padLen := total
	for i := 0; i < 8; i++ {
		env["PAD"] = strings.Repeat("p", int(padLen))
		raw, _ := json.Marshal(mutated)
		delta := total - int64(len(raw))
		if delta == 0 {
			return raw
		}
		padLen += delta
		if padLen < 0 {
			padLen = 0
		}
	}
	panic("create padding did not converge")
}

func ar2Create(t *testing.T, f *userFixture, body map[string]any) (int, map[string]any) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	return code, parsed
}

var ar3WrongImage = "sha256:" + strings.Repeat("bb", 32)

const b8AnswerEnv = `{"SANDBOX_SEAL_ATTESTATION":"b8-cert-value","API_KEY":"b8-api-key-value","SEAL_BOOT_TICKET":"b8-boot-ticket-value","SANDBOX_SEAL_KEY":"b8-seal-key-value"}`

func b12Row(t *testing.T, status int, body string, err error, want string) {
	t.Helper()
	dir := t.TempDir()
	store, err0 := OpenSQLite(dir + "/test.db")
	if err0 != nil {
		t.Fatal(err0)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		if err != nil {
			return 0, nil, err
		}
		return status, []byte(body), nil
	}
	br := &Broker{Store: store,
		AppID:           "broker-1",
		ProviderGateway: gw,
		Now:             cl.Now}
	now := cl.Now()
	if err := store.UpsertListing(context.Background(), &Listing{AppID: "prov-1",
		URL:         "http://prov1.invalid",
		Owner:       "0xowner",
		State:       ListingListed,
		Rate:        b9Rate100(),
		BrokerAppID: "broker-1",
		CreatedAt:   now.Unix(),
		UpdatedAt:   now.Unix()}); err != nil {
		t.Fatal(err)
	}
	o := &Order{ID: "ord-t", ProviderAppID: "prov-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "k-1", CPU: 2, MemGB: 4, DiskGB: 10,
		State: OrderPlacing, CreatedAt: now.Add(-10 * time.Minute).Unix(), UpdatedAt: now.Unix()}
	if err := store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := store.SavePlacingForward(context.Background(), "ord-t", "prov-1", []byte(`{}`), []byte(`{}`), now.Add(-4*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	pf := PlacingForward{OrderID: "ord-t", ProviderAppID: "prov-1", ForwardBody: []byte(`{}`), Payload: []byte(`{}`), UpdatedAt: now.Add(-4 * time.Minute).Unix()}
	br.reapOnePlacing(context.Background(), pf, now)

	fresh, err := store.GetOrder(context.Background(), "ord-t")
	if err != nil {
		t.Fatal(err)
	}
	var claims int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM order_work_claims`).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Fatalf("status %d: the claim was not released", status)
	}
	rows, err := store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	switch want {
	case b12AbandonedWithDelete:
		if fresh.State != OrderAbandoned {
			t.Fatalf("status %d body %q: order %s, want abandoned", status, body, fresh.State)
		}
		if len(rows) != 1 || rows[0].SandboxID != "sbx-table" {
			t.Fatalf("status %d body %q: deletes %+v, want the named sandbox queued", status, body, rows)
		}
	case b12Abandoned:
		if fresh.State != OrderAbandoned {
			t.Fatalf("status %d body %q: order %s, want abandoned", status, body, fresh.State)
		}
		if len(rows) != 0 {
			t.Fatalf("status %d body %q: deletes %+v, want none", status, body, rows)
		}
	case b12TriedAgain:
		if fresh.State != OrderPlacing {
			t.Fatalf("status %d body %q: order %s, want placing to try again", status, body, fresh.State)
		}
		if len(rows) != 0 {
			t.Fatalf("status %d body %q: deletes %+v, want none", status, body, rows)
		}
	}
}

func d20GatewayWithID(id string) *b9Gateway {
	return &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodPost {
			raw, _ := json.Marshal(map[string]any{"id": id, "cpu": 2, "memory": 4, "disk": 10})
			return 200, raw, nil
		}
		return 200, []byte(`{}`), nil
	}}
}

var ar1Image = "sha256:" + strings.Repeat("ab", 32)

func ar3CertEnv(image string) string {
	cert, _ := json.Marshal(map[string]any{"image_hash": image})
	env, _ := json.Marshal(map[string]any{"SANDBOX_SEAL_ATTESTATION": string(cert)})
	return string(env)
}

var b8ForbiddenValues = []string{"b8-api-key-value", "b8-boot-ticket-value", "b8-seal-key-value"}

var ar1OtherImage = "sha256:" + strings.Repeat("cd", 32)

func (s q1HangupStore) PlaceOrder(ctx context.Context, o *Order, heldUntil, now int64, forwardBody, payload []byte, keyState KeyState) error {
	s.before()
	return s.Store.PlaceOrder(ctx, o, heldUntil, now, forwardBody, payload, keyState)
}

func b8Create(t *testing.T, f *userFixture, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	return code, parsed, string(resp)
}

func (a *d10Alerter) Notify(ctx context.Context, kind alert.Kind, severity alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, alert.Entry{Kind: kind, Severity: severity, Message: message, Details: details})
}

func r6SnapList(entries []fakeSnapshotEntry) string {
	raw, _ := json.Marshal(entries)
	return string(raw)
}

type r7bListingServer struct {
	appID      string
	url        string
	rate       atomic.Int64
	snaps      atomic.Value
	failList   atomic.Bool
	slowList   atomic.Bool
	oversize   atomic.Bool
	listCalled atomic.Int64
}

func ar1Snaps(entries ...map[string]any) string {
	raw, _ := json.Marshal(entries)
	return string(raw)
}

func n1Fixture(t *testing.T) *userFixture {
	t.Helper()
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "n1.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	return n1FixtureOnStoreKey(t, store, nil)
}

func ar3BadCertEnv() string {
	env, _ := json.Marshal(map[string]any{"SANDBOX_SEAL_ATTESTATION": `<cert at "13:00">`})
	return string(env)
}

func q1CallCtx(t *testing.T, f *userFixture, ctx context.Context, method, path string, body []byte) (int, []byte) {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	hdr := f.signUserReq(t, method, path, body, f.key)
	var rd io.Reader = bytes.NewReader(body)
	req, err := http.NewRequestWithContext(ctx, method, "http://broker"+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (f *userFixture) envMarkerInDBFiles(marker string) (bool, error) {
	for _, p := range []string{f.dbPath, f.dbPath + "-wal"} {
		raw, err := readFileBytes(p)
		if err != nil {
			return true, err
		}
		if raw != nil && strings.Contains(string(raw), marker) {
			return true, nil
		}
	}
	return false, nil
}

func ar1Snap(name, image string, cpu int64) map[string]any {
	return map[string]any{"name": name, "state": "active", "cpu": cpu, "mem": 4, "disk": 10, "image_hash": image}
}

func b6WantTried(t *testing.T, parsed map[string]any, want []map[string]any) {
	t.Helper()
	tried, ok := parsed["tried"].([]any)
	if !ok {
		t.Fatalf("no tried list: %v", parsed)
	}
	if len(tried) != len(want) {
		t.Fatalf("tried = %v, want %v", tried, want)
	}
	for i, w := range want {
		got, ok := tried[i].(map[string]any)
		if !ok {
			t.Fatalf("tried[%d] = %v", i, tried[i])
		}
		for k, v := range w {
			if got[k] != v {
				t.Fatalf("tried[%d].%s = %v (%v), want %v", i, k, got[k], tried, v)
			}
		}
	}
}

func ar3SealedCreate(t *testing.T, f *userFixture, imageWish bool) (int, map[string]any) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	body := map[string]any{"snapshot": "agentdna-base", "sealed": true, "provider_app_id": "prov-1"}
	if imageWish {
		body["image_hash"] = ar3Image
	}
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	return code, parsed
}

func ar1Create(t *testing.T, f *userFixture, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	forwarded, _ := f.prov2.lastCreateBody.Load().(string)
	return code, parsed, forwarded
}

func b8AssertValuesAbsent(t *testing.T, f *userFixture, logs *observer.ObservedLogs, where string, responseBody string) {
	t.Helper()
	for _, v := range b8ForbiddenValues {
		if strings.Contains(responseBody, v) {
			t.Fatalf("a forbidden env value reached the user's answer %s: %s", v, responseBody)
		}
		for _, p := range []string{f.dbPath, f.dbPath + "-wal"} {
			raw, err := readFileBytes(p)
			if err != nil {
				t.Fatal(err)
			}
			if raw != nil && strings.Contains(string(raw), v) {
				t.Fatalf("a forbidden env value reached the database files (%s) %s", where, v)
			}
		}
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, v) || logFieldsContain(entry, v) {
				t.Fatalf("a forbidden env value reached the log (%s): %s", where, entry.Message)
			}
		}
	}
}

func newR7bListingServer(t *testing.T, appID string, rate int64, snaps string) *r7bListingServer {
	t.Helper()
	s := &r7bListingServer{appID: appID}
	s.rate.Store(rate)
	s.snaps.Store(snaps)
	return s
}

func n1FixtureOnStoreKey(t *testing.T, store *SQLiteStore, brokerKey *ecdsa.PrivateKey) *userFixture {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())
	other := strings.ToLower(otherKey().Hex())
	prov1 := &fakeProviderServer{appID: "prov-1", rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	prov2 := &fakeProviderServer{appID: "prov-2", rate: appauth.Rate{CPUKSecMicros: 500, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
	prov1.snapshots.Store(defaultProviderSnapshots)
	prov2.snapshots.Store(defaultProviderSnapshots)
	if brokerKey == nil {
		brokerKey, err = crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
	}
	brokerResolver, err := appauth.NewStaticResolver("broker-1=" + crypto.PubkeyToAddress(brokerKey.PublicKey).Hex())
	if err != nil {
		t.Fatal(err)
	}
	srv1 := httptest.NewServer(testProviderHandler(prov1, brokerResolver, newTestNonceStore(), t))
	srv2 := httptest.NewServer(testProviderHandler(prov2, brokerResolver, newTestNonceStore(), t))
	t.Cleanup(srv1.Close)
	t.Cleanup(srv2.Close)
	accounts := &stubAccount{
		keys: map[string]Key{
			addr:  {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: addr, Products: []string{"sandbox"}},
			other: {AccountID: "acc-2", PrincipalID: "pr-2", KeyID: other, Products: []string{"sandbox"}},
		},
		verdicts: map[string]Verdict{
			"acc-1/pr-1/" + addr:  {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}},
			"acc-2/pr-2/" + other: {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-2", LeftMicros: left(1_000_000_000)}}},
		},
	}
	now := time.Unix(1800000000, 0)
	br := &Broker{Store: store,
		AppID:         "broker-1",
		Key:           brokerKey,
		SignerAddress: crypto.PubkeyToAddress(brokerKey.PublicKey),
		Accounts:      accounts,
		Now:           func() time.Time { return now },
		userNonces:    newTestNonceStore(),
		orderIDs:      func() string { return fmt.Sprintf("n1-%d", orderSeq.Add(1)) }}
	return &userFixture{t: t, store: store, br: br, key: key, addr: addr,
		prov1: prov1, prov2: prov2, srv1: srv1, srv2: srv2, accounts: accounts,
		ownerKey: otherOwnerKey(), ownerAddr: crypto.PubkeyToAddress(otherOwnerKey().PublicKey)}
}

func r6Excluded(parsed map[string]any) map[string]any {
	counts, _ := parsed["excluded"].(map[string]any)
	return counts
}

func d10HeldOrder(t *testing.T, f *userFixture, id, provider, sandbox string, state OrderState) string {
	t.Helper()
	o := openOrder(id, provider, sandbox, "acc-1", "pr-held", "key-held")
	if state == OrderAbandoned {
		o.State = OrderPlacing
	}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	switch state {
	case OrderClosed:
		if err := f.store.SetOrderForward(context.Background(), id, OrderClosed, f.br.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	case OrderAbandoned:
		if err := f.store.AbandonPlacing(context.Background(), id, f.br.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func r7bCreateWithEnvMarker(t *testing.T, f *userFixture, mutate func(map[string]any)) (int, map[string]any) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	body := map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1",
		"env": map[string]any{"SECRET": "r7b-env-at-rest-marker"}}
	if mutate != nil {
		mutate(body)
	}
	code, parsed, _ := r6Create(t, f, body)
	return code, parsed
}

func (s *r7bListingServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			w.Write([]byte(fmt.Sprintf(`{"sealed_only":false,"account":{"broker_app_id":"broker-1","rate":{"cpu_ksec_micros":%d,"mem_gb_ksec_micros":1,"disk_gb_kmin_micros":1}}}`, s.rate.Load())))
		case "/api/snapshots":
			s.listCalled.Add(1)
			if s.slowList.Load() {
				<-r.Context().Done()
				return
			}
			if s.oversize.Load() {
				w.Write([]byte(`["` + strings.Repeat("x", 9<<20) + `"]`))
				return
			}
			if s.failList.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Write([]byte(s.snaps.Load().(string)))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	})
}

func ar1ForwardedSnapshot(t *testing.T, p *fakeProviderServer) string {
	t.Helper()
	raw, _ := p.lastCreateBody.Load().(string)
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("forwarded body: %v (%s)", err, raw)
	}
	name, _ := got["snapshot"].(string)
	return name
}

func ar3ImageProvider(t *testing.T, f *userFixture) {
	t.Helper()
	raw, _ := json.Marshal([]map[string]any{{"name": "agentdna-base", "state": "active", "cpu": 2, "mem": 4, "disk": 10, "image_hash": ar3Image}})
	f.prov1.snapshots.Store(string(raw))
	f.addListings()
}

func q1WantNothingStored(t *testing.T, store *SQLiteStore, gw *b9Gateway) {
	t.Helper()
	orders, err := store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(orders) != 0 {
		t.Fatalf("%d orders left behind: %+v", len(orders), orders)
	}
	var claims int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM order_work_claims`).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Fatalf("%d work claims left behind", claims)
	}
	var forwards int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM placing_forwards`).Scan(&forwards); err != nil {
		t.Fatal(err)
	}
	if forwards != 0 {
		t.Fatalf("%d placing forwards left behind", forwards)
	}
	if n := gw.callCount(); n != 0 {
		t.Fatalf("the provider was asked %d times", n)
	}
}

func r7bAssertNoEnvMarker(t *testing.T, f *userFixture, stage string) {
	t.Helper()
	has, err := f.envMarkerInDBFiles("r7b-env-at-rest-marker")
	if err != nil {
		t.Fatal(err)
	}
	if has {
		t.Fatalf("the env marker is still in the database or its WAL after %s", stage)
	}
}

func ar1ForwardedSnapshotBody(t *testing.T, p *fakeProviderServer) string {
	t.Helper()
	raw, _ := p.lastCreateBody.Load().(string)
	return raw
}

func logFieldsContain(entry observer.LoggedEntry, needle string) bool {
	for _, f := range entry.Context {
		if s, ok := f.Interface.(string); ok && strings.Contains(s, needle) {
			return true
		}
		if f.String != "" && strings.Contains(f.String, needle) {
			return true
		}
	}
	return false
}

type ar2Provider struct {
	id      string
	state   ListingState
	sealed  bool
	region  string
	cpuRate int64
}

type r7bListingsFixture struct {
	t     *testing.T
	store *SQLiteStore
	br    *Broker
	srvA  *r7bListingServer
	srvB  *r7bListingServer
	srvC  *r7bListingServer
}

var ar2Providers = []ar2Provider{
	{id: "p1", state: ListingListed, cpuRate: 100},
	{id: "p2", state: ListingListed, sealed: true, region: "eu-west", cpuRate: 200},
	{id: "p3", state: ListingSuspended, cpuRate: 50},
	{id: "p4", state: ListingListed, sealed: true, cpuRate: 300},
	{id: "p5", state: ListingListed, region: "eu-central", cpuRate: 400},
	{id: "p6", state: ListingListed, cpuRate: 500},
}

func newR7bListingsFixture(t *testing.T) *r7bListingsFixture {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	srvA := newR7bListingServer(t, "prov-a", 100, `[{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10}]`)
	srvB := newR7bListingServer(t, "prov-b", 200, `[{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10}]`)
	srvC := newR7bListingServer(t, "prov-c", 300, `[{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10}]`)
	servers := map[string]*r7bListingServer{"prov-a": srvA, "prov-b": srvB, "prov-c": srvC}
	var resolverPairs []string
	for appID, s := range servers {
		ts := httptest.NewServer(s.handler())
		t.Cleanup(ts.Close)
		s.url = ts.URL
		resolverPairs = append(resolverPairs, appID+"=0x0000000000000000000000000000000000000001")
	}
	resolver, err := appauth.NewStaticResolver(strings.Join(resolverPairs, ","))
	if err != nil {
		t.Fatal(err)
	}
	owner := common.HexToAddress("0x7777")
	br := &Broker{Store: store,
		AppID:      "broker-1",
		Resolver:   resolver,
		MaxItemAge: 3600,
		Accounts:   &httpStubAccount{},
		Now:        func() time.Time { return time.Unix(1800000000, 0) },
		InfoClient: &HTTPInfoClient{Client: &http.Client{Timeout: 12 * time.Second}},
		OwnerReader: &fakeRegistry{owners: map[string]common.Address{
			"prov-a": owner, "prov-b": owner, "prov-c": owner,
		}}}
	br.ownerCacheTTL = 0
	br.Approved = e2ApprovedList(t)
	br.CodeReader = &e2Code{running: e2RunningGood()}
	for _, s := range servers {
		l := &Listing{AppID: s.appID,
			URL:           s.url,
			Owner:         strings.ToLower(owner.Hex()),
			State:         ListingListed,
			Rate:          appauth.Rate{CPUKSecMicros: 1, MemGBKSecMicros: 1, DiskGBKMinMicros: 1},
			BrokerAppID:   "broker-1",
			FirstListedAt: 1,
			CreatedAt:     1,
			UpdatedAt:     1}
		if err := store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		letIn(t, store, s.appID, strings.ToLower(owner.Hex()), 1)
	}
	return &r7bListingsFixture{t: t, store: store, br: br, srvA: srvA, srvB: srvB, srvC: srvC}
}

func (s *SQLiteStore) KeyUnusable(ctx context.Context, keyID string, now int64) (bool, error) {
	stored, ok, err := s.StoredKeyState(ctx, keyID)
	if err != nil || !ok {
		return false, err
	}
	return stored.unusableAt(now), nil
}
