package e2e_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/proxy"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

const (
	provApp      = "prov-app"
	brokerApp    = "broker-app"
	acctID       = "acc-1"
	principalID  = "pr-1"
	startBalance = int64(1000000000)
)

type longLeaseResolver struct {
	appauth.Resolver
}

func (l *longLeaseResolver) Resolve(ctx context.Context, appID string) (common.Address, []string, time.Time, error) {
	signer, pins, _, err := l.Resolver.Resolve(ctx, appID)
	return signer, pins, time.Now().Add(24 * time.Hour), err
}

type captureWriter struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (c *captureWriter) Write(b []byte) (int, error) {
	c.buf.Write(b)
	return c.ResponseWriter.Write(b)
}

type providerCall struct {
	Method  string
	Path    string
	AppID   string
	Payload string
	Status  int
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock {
	return &testClock{t: time.Now().Truncate(time.Minute)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type fakeSandbox struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	State    string            `json:"state"`
	Labels   map[string]string `json:"labels"`
	CPU      int               `json:"cpu"`
	Memory   int               `json:"memory"`
	Disk     int               `json:"disk"`
	Snapshot string            `json:"snapshot"`
}

type daytonaFake struct {
	mu               sync.Mutex
	seq              int
	boxes            map[string]*fakeSandbox
	snapshots        map[string]daytona.Snapshot
	failNext         map[string]int
	hangs            map[string]bool
	dropFromList     map[string]bool
	destroying       map[string]*fakeSandbox
	swallowStop      bool
	stopsSwallowed   int
	sizeOverrideCPU  int
	sizeOverrideMem  int
	sizeOverrideDisk int
	stopped          map[string]bool
}

func newDaytonaFake() *daytonaFake {
	return &daytonaFake{
		boxes:        map[string]*fakeSandbox{},
		destroying:   map[string]*fakeSandbox{},
		stopped:      map[string]bool{},
		dropFromList: map[string]bool{},
		failNext:     map[string]int{},
		hangs:        map[string]bool{},
		snapshots: map[string]daytona.Snapshot{
			"snap-1": {ID: "snap-1", Name: "snap-1", CPU: 2, Mem: 4, Disk: 10, State: "active"},
		},
	}
}

func (d *daytonaFake) sandboxBody(sb *fakeSandbox) map[string]any {
	return map[string]any{
		"id": sb.ID, "name": sb.Name, "state": sb.State, "labels": sb.Labels,
		"cpu": sb.CPU, "memory": sb.Memory, "disk": sb.Disk,
		"snapshot": sb.Snapshot,
	}
}

func (d *daytonaFake) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (d *daytonaFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := r.Method + " " + r.URL.Path
	if d.failNext[key] > 0 {
		d.failNext[key]--
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if d.hangs[key] {
		<-r.Context().Done()
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/sandbox")
	if r.Method == http.MethodPost && path == "" {
		d.create(w, r)
		return
	}
	if r.Method == http.MethodGet && path == "" {
		d.list(w)
		return
	}
	if !strings.Contains(strings.TrimPrefix(path, "/"), "/") {
		id := strings.TrimPrefix(path, "/")
		switch r.Method {
		case http.MethodGet:
			d.get(w, id)
		case http.MethodDelete:
			d.del(w, id)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 2)
	if len(parts) != 2 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	id, action := parts[0], parts[1]
	sb, ok := d.boxes[id]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch {
	case action == "start" && r.Method == http.MethodPost:
		sb.State = "started"
		delete(d.stopped, id)
		d.writeJSON(w, map[string]any{})
	case action == "stop" && r.Method == http.MethodPost:
		d.stopped[id] = true
		if d.swallowStop {
			d.stopsSwallowed++
			d.writeJSON(w, map[string]any{})
			return
		}
		sb.State = "stopped"
		d.writeJSON(w, map[string]any{})
	case action == "archive" && r.Method == http.MethodPost:
		sb.State = "archived"
		d.writeJSON(w, map[string]any{})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (d *daytonaFake) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Snapshot string            `json:"snapshot"`
		Labels   map[string]string `json:"labels"`
	}
	raw, _ := io.ReadAll(r.Body)
	json.Unmarshal(raw, &body)
	snap, ok := d.snapshots[body.Snapshot]
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	cpu, mem, disk := snap.CPU, snap.Mem, snap.Disk
	if d.sizeOverrideCPU != 0 {
		cpu, mem, disk = d.sizeOverrideCPU, d.sizeOverrideMem, d.sizeOverrideDisk
	}
	d.seq++
	sb := &fakeSandbox{
		ID: fmt.Sprintf("sbx-%d", d.seq), Name: "sbx", State: "started",
		Labels: body.Labels, CPU: cpu, Memory: mem, Disk: disk, Snapshot: body.Snapshot,
	}
	if sb.Labels == nil {
		sb.Labels = map[string]string{}
	}
	d.boxes[sb.ID] = sb
	d.writeJSON(w, d.sandboxBody(sb))
}

func (d *daytonaFake) list(w http.ResponseWriter) {
	items := []map[string]any{}
	for _, sb := range d.boxes {
		if d.dropFromList[sb.ID] {
			continue
		}
		items = append(items, d.sandboxBody(sb))
	}
	for _, sb := range d.destroying {
		body := d.sandboxBody(sb)
		body["state"] = "destroying"
		items = append(items, body)
	}
	d.writeJSON(w, map[string]any{"items": items, "nextCursor": ""})
}

func (d *daytonaFake) get(w http.ResponseWriter, id string) {
	sb, ok := d.boxes[id]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	d.writeJSON(w, d.sandboxBody(sb))
}

func (d *daytonaFake) del(w http.ResponseWriter, id string) {
	sb, ok := d.boxes[id]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	delete(d.boxes, id)
	if sb != nil {
		ghost := *sb
		ghost.State = "destroying"
		d.destroying[id] = &ghost
	}
	w.WriteHeader(http.StatusNoContent)
}

func (d *daytonaFake) fail(method, path string, times int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.failNext[method+" "+path] += times
}

func (d *daytonaFake) hang(method, path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hangs[method+" "+path] = true
}

func (d *daytonaFake) clearDestroying(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.destroying, id)
}

func (d *daytonaFake) setSizeOverride(cpu, mem, disk int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sizeOverrideCPU, d.sizeOverrideMem, d.sizeOverrideDisk = cpu, mem, disk
}

func (d *daytonaFake) state(id string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if sb, ok := d.boxes[id]; ok {
		return sb.State
	}
	return "gone"
}

func (d *daytonaFake) labels(id string) map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if sb, ok := d.boxes[id]; ok {
		return sb.Labels
	}
	return nil
}

func (d *daytonaFake) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.boxes)
}

type stubBillingHooks struct{}

func (stubBillingHooks) OnCreate(context.Context, string, string, int, int) {}
func (stubBillingHooks) OnStart(context.Context, string, string, int, int)  {}
func (stubBillingHooks) OnStop(context.Context, string)                     {}
func (stubBillingHooks) OnDelete(context.Context, string)                   {}
func (stubBillingHooks) OnArchive(context.Context, string)                  {}
func (stubBillingHooks) EnsureSession(context.Context, string, string)      {}

type stubOwnerReader struct {
	owner string
}

func (s stubOwnerReader) AppOwner(context.Context, string) (common.Address, error) {
	return common.HexToAddress(s.owner), nil
}

type providerSide struct {
	rdb      *redis.Client
	mr       *miniredis.Miniredis
	handler  *proxy.Handler
	ledger   *acctusage.Ledger
	sampler  *acctusage.Sampler
	reporter *acctusage.Reporter
	key      *ecdsa.PrivateKey
	engine   http.Handler
	daytona  *daytona.Client
}

type brokerSide struct {
	store  *acctbroker.SQLiteStore
	broker *acctbroker.Broker
	hl     http.Handler
	srv    *httptest.Server
	acc    *accountfake.Client
}

type env struct {
	t                   *testing.T
	clock               *testClock
	daytonaF            *daytonaFake
	daytonaS            *httptest.Server
	prov                *providerSide
	provS               *httptest.Server
	provDown            atomic.Bool
	dropCreateResponses atomic.Int32
	brok                *brokerSide
	brokDown            atomic.Bool
	brokerKey           *ecdsa.PrivateKey
	private             struct {
		ownerKey  *ecdsa.PrivateKey
		ownerAddr string
		userKey   *ecdsa.PrivateKey
		userAddr  string
		provKey   *ecdsa.PrivateKey
		mr        *miniredis.Miniredis
		dbPath    string
		provFront *httptest.Server
		brokFront *httptest.Server
	}
	rate          appauth.Rate
	provStops     sync.Map
	mu            sync.Mutex
	providerCalls []providerCall
	usageReports  []string
	usageAnswers  []string
}

func (e *env) note(format string, args ...any) {
	e.t.Logf("harness note: "+format, args...)
}

func newEnv(t *testing.T, rate appauth.Rate) *env {
	t.Helper()
	gin.SetMode(gin.TestMode)
	e := &env{t: t, clock: newTestClock(), rate: rate}
	e.private.ownerKey, _ = crypto.GenerateKey()
	e.private.userKey, _ = crypto.GenerateKey()
	e.private.provKey, _ = crypto.GenerateKey()
	e.brokerKey, _ = crypto.GenerateKey()
	e.private.ownerAddr = strings.ToLower(crypto.PubkeyToAddress(e.private.ownerKey.PublicKey).Hex())
	e.private.userAddr = strings.ToLower(crypto.PubkeyToAddress(e.private.userKey.PublicKey).Hex())
	e.daytonaF = newDaytonaFake()
	e.daytonaS = httptest.NewServer(e.daytonaF)
	t.Cleanup(e.daytonaS.Close)
	e.private.mr = miniredis.RunT(t)
	e.private.dbPath = t.TempDir() + "/db.sqlite"
	e.startBroker()
	e.private.brokFront = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/usage" {
			raw, _ := io.ReadAll(r.Body)
			e.mu.Lock()
			e.usageReports = append(e.usageReports, string(raw))
			e.mu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(raw))
			if e.brokDown.Load() {
				panic(http.ErrAbortHandler)
			}
			cw := &captureWriter{ResponseWriter: w}
			e.brok.hl.ServeHTTP(cw, r)
			e.mu.Lock()
			e.usageAnswers = append(e.usageAnswers, cw.buf.String())
			e.mu.Unlock()
			return
		}
		if e.brokDown.Load() {
			panic(http.ErrAbortHandler)
		}
		e.brok.hl.ServeHTTP(w, r)
	}))
	t.Cleanup(e.private.brokFront.Close)
	e.startProvider()
	e.private.provFront = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if e.provDown.Load() {
			panic(http.ErrAbortHandler)
		}
		if n := e.dropCreateResponses.Load(); n > 0 && r.Method == http.MethodPost && r.URL.Path == "/api/sandbox" {
			e.dropCreateResponses.Add(-1)
			hj, ok := w.(http.Hijacker)
			if ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					conn.Close()
					return
				}
			}
			panic(http.ErrAbortHandler)
		}
		e.prov.engine.ServeHTTP(w, r)
	}))
	t.Cleanup(e.private.provFront.Close)
	return e
}

func (e *env) providerURL() string {
	return e.private.provFront.URL
}

func (e *env) brokerURL() string {
	return e.private.brokFront.URL
}

func (e *env) startProvider() {
	t := e.t
	rdb := redis.NewClient(&redis.Options{Addr: e.private.mr.Addr()})
	e.prov = &providerSide{rdb: rdb, key: e.private.provKey}
	dtona := daytona.NewClient(e.daytonaS.URL, "key")
	e.prov.daytona = dtona
	brokerResolver, err := appauth.NewStaticResolver(brokerApp + "=" + crypto.PubkeyToAddress(e.brokerKey.PublicKey).Hex())
	if err != nil {
		t.Fatal(err)
	}
	h := proxy.NewHandler(dtona, stubBillingHooks{}, nil, nil, nil, nil, nil, nil, nil, "", nil, "", rdb, zap.NewNop(), "", nil, nil, 0)
	ledger := acctusage.NewLedger(rdb)
	e.prov.ledger = ledger
	h.Account = &proxy.AccountRoute{Ledger: ledger, Rate: protoRate(e.rate), MaxStaleSecs: 600}
	e.prov.handler = h
	engine := gin.New()
	walletMw := auth.MiddlewareWithOptions(rdb, auth.Options{})
	api := engine.Group("/api", auth.AppOrWalletMiddleware(walletMw, rdb, provApp, brokerResolver, func(id string) bool { return id == brokerApp }, time.Now))
	api.Use(func(c *gin.Context) {
		c.Next()
		e.mu.Lock()
		e.providerCalls = append(e.providerCalls, providerCall{
			Method: c.Request.Method, Path: c.Request.URL.Path,
			AppID: c.GetString("app_id"), Payload: func() string {
				v, _ := c.Get("app_payload")
				if b, ok := v.(json.RawMessage); ok {
					return string(b)
				} else {
					return fmt.Sprintf("%T %v", v, v)
				}
			}(),
			Status: c.Writer.Status(),
		})
		e.mu.Unlock()
	})
	h.Register(api)
	engine.GET("/api/snapshots", func(c *gin.Context) {
		e.daytonaF.mu.Lock()
		snaps := make([]daytona.Snapshot, 0, len(e.daytonaF.snapshots))
		for _, sn := range e.daytonaF.snapshots {
			snaps = append(snaps, sn)
		}
		e.daytonaF.mu.Unlock()
		sort.Slice(snaps, func(i, j int) bool { return snaps[i].Name < snaps[j].Name })
		c.JSON(http.StatusOK, snaps)
	})
	engine.GET("/api/info", func(c *gin.Context) {
		r := h.Account.Rate
		c.JSON(http.StatusOK, gin.H{
			"app_id": provApp, "sealed_only": false,
			"account": gin.H{
				"broker_app_id": brokerApp,
				"rate": gin.H{
					"cpu_ksec_micros":     r.CPUKSecMicros,
					"mem_gb_ksec_micros":  r.MemGBKSecMicros,
					"disk_gb_kmin_micros": r.DiskGBKMinMicros,
				},
			},
		})
	})
	queueStop := func(ctx context.Context, sandboxID, reason string) error {
		e.provStops.Store(sandboxID, reason)
		if err := dtona.StopSandbox(ctx, sandboxID); err != nil {
			e.note("queue stop %s: %v", sandboxID, err)
			return err
		}
		return nil
	}
	sampler := acctusage.NewSampler(ledger, dtona, e.clock, zap.NewNop(), alert.Nop{})
	sampler.Lookup = dtona
	sampler.QueueStop = queueStop
	e.prov.sampler = sampler
	e.prov.reporter = acctusage.NewReporter(acctusage.ReporterDeps{
		Ledger: ledger, Lister: dtona, SignKey: e.prov.key, OwnAppID: provApp, BrokerAppID: brokerApp,
		BrokerURL: e.brokerURL(), MaxStaleSecs: 600, Mock: true, Alerter: alert.Nop{},
		QueueStop: queueStop, Now: e.clock.Now, Log: zap.NewNop(),
	})
	if e.provS != nil {
		e.provS.Close()
	}
	e.provS = httptest.NewServer(engine)
	e.prov.engine = engine
	t.Cleanup(e.provS.Close)
}

func (e *env) startBroker() {
	t := e.t
	store, err := acctbroker.OpenSQLite(e.private.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	side := &brokerSide{store: store}
	accounts := accountfake.NewFromAt(accountfake.File{
		Keys: map[string]accountfake.KeyEntry{
			e.private.userAddr: {AccountID: acctID, PrincipalID: principalID, Products: []string{"sandbox"}},
		},
		Balances: map[string]int64{acctID: startBalance},
	}, func() int64 { return e.clock.Now().Unix() })
	if e.brok != nil {
		accounts = e.brok.acc
	}
	side.acc = accounts
	providerResolver, err := appauth.NewStaticResolver(provApp + "=" + crypto.PubkeyToAddress(e.private.provKey.PublicKey).Hex())
	if err != nil {
		t.Fatal(err)
	}
	providerResolver = &longLeaseResolver{Resolver: providerResolver}
	info := &acctbroker.HTTPInfoClient{Client: &http.Client{Timeout: 10 * time.Second}}
	broker := acctbroker.NewBroker(store, brokerApp, 16602, "0x1234567890123456789012345678901234567890",
		providerResolver, stubOwnerReader{owner: e.private.ownerAddr}, info, accounts, e.clock.Now)
	broker.SetKeys(e.brokerKey, crypto.PubkeyToAddress(e.brokerKey.PublicKey))
	broker.SetNonces(acctbroker.NewAppNonceStore(store), acctbroker.NewUserNonceStore(store))
	broker.SetOrderIDs(uuid.NewString)
	broker.SetInsecureListings(true)
	broker.SetGateway(acctbroker.NewGateway(e.brokerKey, brokerApp, false))
	side.broker = broker
	side.hl = broker.Handler()
	if e.brok != nil {
		e.brok.srv.Close()
	}
	e.brok = side
	side.srv = httptest.NewServer(broker.Handler())
	t.Cleanup(side.srv.Close)
}

func (e *env) step15() {
	e.clock.Advance(15 * time.Second)
	if err := e.prov.sampler.Tick(context.Background()); err != nil {
		e.note("sampler: %v", err)
	}
	if e.clock.Now().Unix()%60 == 0 {
		if err := e.prov.reporter.ReportOnce(context.Background()); err != nil {
			e.note("reporter: %v", err)
		}
	}
	e.brokerPass()
}

func (e *env) runFor(d time.Duration) {
	for i := time.Duration(0); i < d; i += 15 * time.Second {
		e.step15()
	}
}

func (e *env) brokerPass() {
	ctx := context.Background()
	if err := e.brok.broker.DrainOutbox(ctx, 100); err != nil {
		e.note("drain outbox: %v", err)
	}
	if err := e.brok.broker.PollFeed(ctx); err != nil {
		e.note("poll feed: %v", err)
	}
	if err := e.brok.broker.RefreshOpenOrderTriples(ctx); err != nil {
		e.note("refresh triples: %v", err)
	}
	if err := e.brok.broker.ReapPlacingOrders(ctx); err != nil {
		e.note("reaper: %v", err)
	}
	if err := e.brok.broker.ProcessProviderDeletes(ctx); err != nil {
		e.note("provider deletes: %v", err)
	}
}

func (e *env) flipVerdict(serve bool, reason string) {
	e.brok.acc.SetStopped(acctID, !serve, reason)
	e.brok.acc.PushEvent(accountfake.FeedEvent{
		AccountID: acctID, PrincipalID: principalID, KeyID: e.private.userAddr, Type: "verdict", Reason: reason,
	})
	e.brokerPass()
}

func (e *env) balance() int64 {
	return e.brok.acc.Balance(acctID)
}

func protoRate(r appauth.Rate) proxy.AccountRate {
	return proxy.AccountRate{CPUKSecMicros: r.CPUKSecMicros, MemGBKSecMicros: r.MemGBKSecMicros, DiskGBKMinMicros: r.DiskGBKMinMicros}
}
