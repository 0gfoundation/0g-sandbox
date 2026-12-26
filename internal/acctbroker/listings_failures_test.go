package acctbroker

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/ecdsa"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
)

func ar8BudgetProviders(t *testing.T, f *e2Fixture, count int) {
	t.Helper()
	for p := 0; p < count; p++ {
		appID := fmt.Sprintf("budget-%03d", p)
		f.wired(t, appID, true)
		snaps := []SnapshotSize{}
		for j := 0; j < 20; j++ {
			snaps = append(snaps, SnapshotSize{Name: fmt.Sprintf("snap-%02d", j), State: "active",
				CPU: 2, MemGB: 4, DiskGB: 10, ImageHash: fmt.Sprintf("sha256:%064d", j)})
		}
		if _, err := f.store.ReplaceProviderSnapshots(context.Background(), appID, snaps); err != nil {
			t.Fatal(err)
		}
		for o := 0; o < 40; o++ {
			order := openOrder(fmt.Sprintf("ord-%s-%02d", appID, o), appID, fmt.Sprintf("sbx-%s-%02d", appID, o), "acc-1", "pr-1", "key-1")
			if err := f.store.CreateOrder(context.Background(), order); err != nil {
				t.Fatal(err)
			}
		}
	}
}

type d3CountingReader struct {
	n    *atomic.Int64
	body io.ReadCloser
}

func (r *d3CountingReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	r.n.Add(int64(n))
	return n, err
}

func (f *userFixture) createSandboxAt(t *testing.T, provider string) (int, []byte) {
	t.Helper()
	return f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = provider
	}), nil)
}

var b4FixedNoteTexts = map[string]bool{
	noteIdentityFailed:  true,
	noteOwnerUnreadable: true,
	noteUnreachable:     true,
	noteOwnerChanged:    true,
	noteUnverified:      true,
	noteOtherBroker:     true,
	notePriceRange:      true,
	noteCodeUnreadable:  true,
	noteCodeNotApproved: true,
}

func (r *d3CountingReader) Close() error { return r.body.Close() }

func e5SeedProvider(t *testing.T, f *userFixture, app, url string, state ListingState) {
	t.Helper()
	owner := strings.ToLower(f.ownerAddr.Hex())
	l := &Listing{AppID: app,
		URL:           url,
		Owner:         owner,
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		Rate:          b9Rate100(),
		FirstListedAt: 1,
		CreatedAt:     1,
		UpdatedAt:     1,
		Region:        "eu-west",
		RunningCode:   e2RunningGood(),
		Code:          "provider 0.6.0",
		CodeApproved:  true,
		CodeReadAt:    1}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if seen, err := f.store.GetListing(context.Background(), app); err != nil || seen.Admission != AdmissionAdmitted {
		letIn(t, f.store, app, owner, 1)
	}
	switch state {
	case ListingStopped:
		e5MoveProvider(t, f, app, AdmissionStopped, false, true)
	case ListingSuspended:
		e5MoveProvider(t, f, app, AdmissionAdmitted, true, true)
	case ListingPending:
		e5MoveProvider(t, f, app, AdmissionPending, false, true)
	}
	if got, err := f.store.GetListing(context.Background(), app); err != nil || got.State != state {
		t.Fatalf("it is %+v, %v", got, err)
	}
}

type d3CountingTransport struct {
	n    *atomic.Int64
	base http.RoundTripper
}

func newE3Info() *e3Info {
	return &e3Info{infos: map[string]*ProviderInfo{}, snaps: map[string][]SnapshotSize{},
		hang: map[string]chan struct{}{}, calls: map[string]*atomic.Int64{}}
}

type b4ServerBehavior struct {
	failInfo    atomic.Bool
	failList    atomic.Bool
	hangInfo    chan struct{}
	hangListed  atomic.Bool
	slowInfo    time.Duration
	rate        atomic.Int64
	brokerID    atomic.Value
	snaps       atomic.Value
	infoEntered chan struct{}
	enteredOnce sync.Once
}

func (t *d3CountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &d3CountingReader{n: t.n, body: resp.Body}
	return resp, nil
}

func ar8Get(t *testing.T, f *e2Fixture, path string) *httptest.ResponseRecorder {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec
}

func newD3Client(n *atomic.Int64) *http.Client {
	return &http.Client{Transport: &d3CountingTransport{base: http.DefaultTransport, n: n}, Timeout: 5 * time.Second}
}

func ar8Fastest(t *testing.T, get func() *httptest.ResponseRecorder) time.Duration {
	t.Helper()
	return fastestOf(t, 5, func() error {
		if rec := get(); rec.Code != http.StatusOK {
			return fmt.Errorf("answered %d", rec.Code)
		}
		return nil
	})
}

func newB4Server() *b4ServerBehavior {
	s := &b4ServerBehavior{}
	s.rate.Store(100)
	s.brokerID.Store("broker-1")
	s.snaps.Store(`[{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10}]`)
	return s
}

func d3Endless(w http.ResponseWriter) {
	buf := make([]byte, 4096)
	for i := range buf {
		buf[i] = 'a'
	}
	for {
		if _, err := w.Write(buf); err != nil {
			return
		}
	}
}

type errResolver struct{ err error }

func (r errResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	return common.Address{}, nil, time.Time{}, r.err
}

func (f *e3Info) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snaps[url], nil
}

func (s *b4ServerBehavior) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			if s.infoEntered != nil {
				s.enteredOnce.Do(func() { close(s.infoEntered) })
			}
			if s.slowInfo > 0 {
				time.Sleep(s.slowInfo)
			}
			if s.hangInfo != nil {
				<-s.hangInfo
			}
			if s.failInfo.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Write([]byte(fmt.Sprintf(`{"sealed_only":false,"account":{"broker_app_id":%q,"rate":{"cpu_ksec_micros":%d,"mem_gb_ksec_micros":1,"disk_gb_kmin_micros":1}}}`,
				s.brokerID.Load(), s.rate.Load())))
		case "/api/snapshots":
			if s.hangListed.Load() {
				<-r.Context().Done()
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

type e3Alerter struct {
	mu     sync.Mutex
	kinds  []string
	detail []map[string]any
}

func (a *e3Alerter) Notify(ctx context.Context, kind alert.Kind, sev alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, string(kind))
	a.detail = append(a.detail, details)
}

// e5MoveProvider brings a provider into a state the way the broker does it.
func e5MoveProvider(t *testing.T, f *userFixture, app string, admission ListingAdmission, suspended, approved bool) {
	t.Helper()
	ctx := context.Background()
	if admission == AdmissionStopped {
		if ok, err := f.store.StopListing(ctx, app, "0xadmin", "operator asked", 2); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	l, err := f.store.GetListing(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	w := storedAs(*l)
	w.Admission, w.Suspended, w.CheckedAt = admission, suspended, 3
	if suspended {
		w.Note = noteUnreachable
	}
	w.takeCode(&codeReading{running: e2RunningGood(), at: 3, name: "provider 0.6.0", approved: true})
	if !approved {
		w.Note = noteCodeNotApproved
		w.takeCode(&codeReading{running: e3WrongRunning(), at: 3, why: "a start of code that is not approved"})
	}
	w.State = StateOf(w.Admission, w.Suspended)
	if ok, err := f.store.WriteCheck(ctx, app, l.Version, w); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func e3Insert(t *testing.T, f *e2Fixture, app string, mut ...func(*Listing)) Listing {
	t.Helper()
	url := "https://" + app + ".example"
	owner := strings.ToLower(f.owners.owners[app].Hex())
	l := &Listing{AppID: app,
		URL:            url,
		Owner:          owner,
		BrokerAppID:    "broker-1",
		Rate:           appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		FirstListedAt:  1,
		CreatedAt:      1,
		UpdatedAt:      1,
		AdmissionOwner: owner,
		RunningCode:    e2RunningGood(),
		Code:           "provider 0.6.0",
		CodeApproved:   true,
		CodeReadAt:     1}
	for _, m := range mut {
		m(l)
	}
	want := l.Admission
	if want == "" {
		want = AdmissionPending
	}
	l.Admission = AdmissionPending
	l.State = ListingPending
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	switch want {
	case AdmissionAdmitted:
		letIn(t, f.store, app, owner, 1)
	case AdmissionStopped:
		letIn(t, f.store, app, owner, 1)
		if applied, err := f.store.StopListing(context.Background(), app, "0xadmin", "operator asked", 2); err != nil || !applied {
			t.Fatal(applied, err)
		}
	}
	got, err := f.store.GetListing(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	return *got
}

type b4Fixture struct {
	t      *testing.T
	store  *SQLiteStore
	br     *Broker
	apps   []string
	srvs   map[string]*b4ServerBehavior
	urls   map[string]string
	reg    *fakeRegistry
	res    *fakeResolver
	ownKey *ecdsa.PrivateKey
}

type ar8HangInfo struct {
	inner InfoClient
	hangs map[string]bool
}

func (h *ar8HangInfo) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	if h.hangs[url] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.inner.FetchSnapshots(ctx, url, pins)
}

func (a *e3Alerter) kindsSoFar() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.kinds))
	copy(out, a.kinds)
	return out
}

func TestAR8RefreshListingsEndsWithFiveHangingChecks(t *testing.T) {
	setLimit(t, &checkTotalLimit, 2*time.Second)
	f := newE2Fixture(t)
	hangs := map[string]bool{}
	for i := 0; i < 5; i++ {
		appID := fmt.Sprintf("hang-%d", i)
		hangs["https://"+appID+".example"] = true
	}
	ar8BudgetProviders(t, f, 195)
	for i := 0; i < 5; i++ {
		f.wired(t, fmt.Sprintf("hang-%d", i), true)
	}
	f.br.InfoClient = &ar8HangInfo{inner: f.info, hangs: hangs}
	started := time.Now()
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	if elapsed > 5*checkTotalLimit*raceSlowdown {
		t.Fatalf("the refresh pass took %s with five hanging checks (one check's limit is %s)", elapsed, checkTotalLimit)
	}
	checked, err := f.store.query(context.Background(), `SELECT COUNT(*) FROM listings WHERE checked_at > 0`)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	checked.Next()
	checked.Scan(&n)
	checked.Close()
	if n < 200 {
		t.Fatalf("only %d of 200 providers were checked", n)
	}
	for i := 0; i < 5; i++ {
		l, err := f.store.GetListing(context.Background(), fmt.Sprintf("hang-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if l.RefreshNote != noteUnreachable {
			t.Fatalf("hanging provider %d note %q", i, l.RefreshNote)
		}
	}
	l, _ := f.store.GetListing(context.Background(), "budget-000")
	if l.RefreshNote != "" {
		t.Fatalf("a healthy provider was left with note %q", l.RefreshNote)
	}
}

func (f *b4Fixture) refresh() {
	f.t.Helper()
	if err := f.br.RefreshListings(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *b4Fixture) listing(app string) *Listing {
	f.t.Helper()
	l, err := f.store.GetListing(context.Background(), app)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func TestB4OnePassingFailureKeepsTheListingListed(t *testing.T) {
	f := newB4Fixture(t)
	f.srvs["prov-b"].failList.Store(true)
	f.srvs["prov-a"].rate.Store(111)
	f.srvs["prov-c"].rate.Store(333)
	f.refresh()
	for _, app := range f.apps {
		if state := f.listing(app).State; state != ListingListed {
			t.Fatalf("%s state = %s after one passing failure, want listed", app, state)
		}
	}
	if got := f.listing("prov-b").Rate.CPUKSecMicros; got != 1 {
		t.Fatalf("prov-b rate = %d after a failed refresh, want the old one", got)
	}
	for _, app := range []string{"prov-a", "prov-c"} {
		want := int64(111)
		if app == "prov-c" {
			want = 333
		}
		if got := f.listing(app).Rate.CPUKSecMicros; got != want {
			t.Fatalf("%s rate = %d, want %d", app, got, want)
		}
	}
}

func TestB4ThirdConsecutiveFailureSuspendsAndRecoveryRelists(t *testing.T) {
	f := newB4Fixture(t, "prov-a")
	f.srvs["prov-a"].failList.Store(true)
	f.refresh()
	if state := f.listing("prov-a").State; state != ListingListed {
		t.Fatalf("state after the first failure = %s", state)
	}
	f.refresh()
	if state := f.listing("prov-a").State; state != ListingListed {
		t.Fatalf("state after the second failure = %s", state)
	}
	f.refresh()
	l := f.listing("prov-a")
	if l.State != ListingSuspended {
		t.Fatalf("state after the third consecutive failure = %s", l.State)
	}
	if !b4FixedNoteTexts[l.RefreshNote] {
		t.Fatalf("suspend note %q is not one of the fixed texts", l.RefreshNote)
	}
	if f.br.trustsApp("prov-a") {
		t.Fatal("a suspended listing is still trusted")
	}
	f.srvs["prov-a"].failList.Store(false)
	f.srvs["prov-a"].rate.Store(222)
	f.refresh()
	l = f.listing("prov-a")
	if l.State != ListingListed {
		t.Fatalf("state after recovery = %s", l.State)
	}
	if l.Rate.CPUKSecMicros != 222 {
		t.Fatalf("rate after recovery = %d, want the refreshed one", l.Rate.CPUKSecMicros)
	}
	if !f.br.trustsApp("prov-a") {
		t.Fatal("a recovered listing is not trusted again")
	}
}

func TestB4ASuccessResetsTheFailureStreak(t *testing.T) {
	f := newB4Fixture(t, "prov-a")
	f.srvs["prov-a"].failList.Store(true)
	f.refresh()
	f.refresh()
	f.srvs["prov-a"].failList.Store(false)
	f.refresh()
	f.srvs["prov-a"].failList.Store(true)
	for i := 0; i < 2; i++ {
		f.refresh()
		if state := f.listing("prov-a").State; state != ListingListed {
			t.Fatalf("state after failure %d of the new streak = %s", i+1, state)
		}
	}
	f.refresh()
	if state := f.listing("prov-a").State; state != ListingSuspended {
		t.Fatalf("state after a full new streak = %s", state)
	}
}

func TestB4DefiniteAnswersSuspendAtOnce(t *testing.T) {
	f := newB4Fixture(t, "prov-a", "prov-b")
	cases := []struct {
		app  string
		note string
		set  func()
	}{
		{"prov-a", notePriceRange, func() { f.srvs["prov-a"].rate.Store(-5) }},
		{"prov-b", noteOtherBroker, func() { f.srvs["prov-b"].brokerID.Store("broker-2") }},
	}
	for _, c := range cases {
		c.set()
	}
	f.refresh()
	for _, c := range cases {
		l := f.listing(c.app)
		if l.State != ListingSuspended {
			t.Fatalf("%s state = %s after a definite answer, want suspended", c.app, l.State)
		}
		if l.RefreshNote != c.note {
			t.Fatalf("%s note = %q, want %q", c.app, l.RefreshNote, c.note)
		}
		if f.br.trustsApp(c.app) {
			t.Fatalf("%s is still trusted after a definite answer", c.app)
		}
	}
}

func TestB4UnverifiedAppSuspendsAtOnce(t *testing.T) {
	f := newB4Fixture(t, "prov-a")
	f.reg.errs = map[string]error{"prov-a": fmt.Errorf("tapp answers: %w", ErrAppNotVerified)}
	f.refresh()
	l := f.listing("prov-a")
	if l.State != ListingSuspended {
		t.Fatalf("state after NotFound = %s", l.State)
	}
	if l.RefreshNote != "app no longer verified" {
		t.Fatalf("note = %q, want the unverified text", l.RefreshNote)
	}
}

func TestB4SuspendedListingShowsInThePublicListWithAReason(t *testing.T) {
	f := newB4Fixture(t, "prov-a", "prov-b")
	f.srvs["prov-b"].failList.Store(true)
	f.refresh()
	f.refresh()
	f.refresh()
	if state := f.listing("prov-b").State; state != ListingSuspended {
		t.Fatalf("prov-b was not suspended: %s", state)
	}
	resp, err := f.br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Listings []struct {
			AppID     string `json:"app_id"`
			State     string `json:"state"`
			Note      string `json:"refresh_note"`
			Snapshots []any  `json:"snapshots"`
		} `json:"listings"`
	}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		t.Fatal(err)
	}
	byApp := map[string]int{}
	for i, l := range parsed.Listings {
		byApp[l.AppID] = i
	}
	idx, ok := byApp["prov-b"]
	if !ok {
		t.Fatalf("the suspended provider is missing from the public list: %s", resp)
	}
	sb := parsed.Listings[idx]
	if sb.State != string(ListingSuspended) {
		t.Fatalf("prov-b shown as %s, want suspended", sb.State)
	}
	if !b4FixedNoteTexts[sb.Note] {
		t.Fatalf("prov-b reason %q is not one of the fixed texts", sb.Note)
	}
	if sb.Snapshots == nil {
		t.Fatalf("prov-b snapshots = null, want an empty array: %s", resp)
	}
	sa := parsed.Listings[byApp["prov-a"]]
	if sa.State != string(ListingListed) {
		t.Fatalf("prov-a shown as %s, want listed", sa.State)
	}
	if len(sa.Snapshots) != 1 {
		t.Fatalf("prov-a snapshots = %v, want the one active snapshot", sa.Snapshots)
	}
}

func TestRefreshSuspendsEachDefiniteFailureAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *e2Fixture)
		note  string
	}{
		{"unverified", func(t *testing.T, f *e2Fixture) {
			f.res.errs = map[string]error{"prov-1": fmt.Errorf("%w: gone", ErrAppNotVerified)}
		}, noteUnverified},
		{"code", func(t *testing.T, f *e2Fixture) {
			f.code.running = e3WrongRunning()
		}, noteCodeNotApproved},
		{"other-broker", func(t *testing.T, f *e2Fixture) {
			bad := goodInfo()
			bad.BrokerAppID = "broker-2"
			f.info.infos["https://prov-1.example"] = bad
		}, noteOtherBroker},
		{"price", func(t *testing.T, f *e2Fixture) {
			bad := goodInfo()
			bad.Rate.CPUKSecMicros = maxRateMicros + 1
			f.info.infos["https://prov-1.example"] = bad
		}, notePriceRange},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2Fixture(t)
			f.wired(t, "prov-1", false)
			e3Insert(t, f, "prov-1", func(l *Listing) { l.Admission = AdmissionAdmitted })
			tc.setup(t, f)
			if err := f.br.RefreshListings(context.Background()); err != nil {
				t.Fatal(err)
			}
			l, err := f.store.GetListing(context.Background(), "prov-1")
			if err != nil {
				t.Fatal(err)
			}
			if l.State != ListingSuspended || !l.Suspended {
				t.Fatalf("state %s suspended=%v, want suspended", l.State, l.Suspended)
			}
			if l.RefreshNote != tc.note {
				t.Fatalf("note %q, want %q", l.RefreshNote, tc.note)
			}
		})
	}
}
