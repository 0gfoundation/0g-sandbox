package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

var b4FixedNoteTexts = map[string]bool{
	"resolver failed":                  true,
	"owner unreadable":                 true,
	"provider unreachable":             true,
	"owner changed":                    true,
	"app no longer verified":           true,
	"broker_app_id is not this broker": true,
	"rate out of range":                true,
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

func newB4Server() *b4ServerBehavior {
	s := &b4ServerBehavior{}
	s.rate.Store(100)
	s.brokerID.Store("broker-1")
	s.snaps.Store(`[{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10}]`)
	return s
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

func newB4Fixture(t *testing.T, apps ...string) *b4Fixture {
	t.Helper()
	if len(apps) == 0 {
		apps = []string{"prov-a", "prov-b", "prov-c"}
	}
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	ownKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	owner := crypto.PubkeyToAddress(ownKey.PublicKey)
	owners := map[string]common.Address{}
	srvs := map[string]*b4ServerBehavior{}
	urls := map[string]string{}
	for _, app := range apps {
		owners[app] = owner
		s := newB4Server()
		srvs[app] = s
		ts := httptest.NewServer(s.handler())
		t.Cleanup(ts.Close)
		urls[app] = ts.URL
	}
	reg := &fakeRegistry{owners: owners}
	res := &fakeResolver{signers: map[string]common.Address{}, lease: 10 * time.Minute}
	for _, app := range apps {
		res.signers[app] = common.HexToAddress("0x1")
	}
	br := &Broker{
		Store: store, AppID: "broker-1", ChainID: 16602,
		Registry: "0x1234567890123456789012345678901234567890",
		Resolver: res, MaxItemAge: 3600,
		InfoClient:  &HTTPInfoClient{Client: &http.Client{Timeout: 5 * time.Second}},
		OwnerReader: reg,
		Now:         func() time.Time { return time.Now() },
	}
	br.ownerCacheTTL = 0
	for _, app := range apps {
		l := &Listing{AppID: app, URL: urls[app], Registry: br.Registry, ChainID: br.ChainID,
			Owner: strings.ToLower(owner.Hex()), Nonce: app, ExpiresAt: time.Now().Add(time.Hour).Unix(),
			State: ListingListed, Rate: appauth.Rate{CPUKSecMicros: 1, MemGBKSecMicros: 1, DiskGBKMinMicros: 1},
			BrokerAppID: "broker-1", FirstListedAt: 1, CreatedAt: 1, UpdatedAt: 1}
		if err := store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	return &b4Fixture{t: t, store: store, br: br, apps: apps, srvs: srvs, urls: urls, reg: reg, res: res, ownKey: ownKey}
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
	f := newB4Fixture(t, "prov-a", "prov-b", "prov-c")
	cases := []struct {
		app  string
		note string
		set  func()
	}{
		{"prov-a", "rate out of range", func() { f.srvs["prov-a"].rate.Store(-5) }},
		{"prov-b", "broker_app_id is not this broker", func() { f.srvs["prov-b"].brokerID.Store("broker-2") }},
		{"prov-c", "owner changed", func() {
			next, err := crypto.GenerateKey()
			if err != nil {
				t.Fatal(err)
			}
			f.reg.owners["prov-c"] = crypto.PubkeyToAddress(next.PublicKey)
		}},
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

func TestB4AHangingProviderDoesNotDelayTheOthers(t *testing.T) {
	f := newB4Fixture(t, "prov-a", "prov-b", "prov-c")
	f.srvs["prov-a"].hangListed.Store(true)
	f.srvs["prov-b"].rate.Store(222)
	f.srvs["prov-c"].rate.Store(333)
	start := time.Now()
	go func() {
		if err := f.br.RefreshListings(context.Background()); err != nil {
			f.t.Error(err)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b, c := f.listing("prov-b").Rate.CPUKSecMicros, f.listing("prov-c").Rate.CPUKSecMicros
		if b == 222 && c == 333 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("a hanging provider delayed the others for %s", time.Since(start))
}

func TestB4AHangingProviderDoesNotHoldThePassLongerThanItsCap(t *testing.T) {
	setLimit(t, &listingWorkerTimeout, 300*time.Millisecond)
	f := newB4Fixture(t, "prov-a", "prov-b")
	f.srvs["prov-a"].hangListed.Store(true)
	start := time.Now()
	f.refresh()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a hanging provider held the pass for %s beyond its worker cap", elapsed)
	}
	if state := f.listing("prov-b").State; state != ListingListed {
		t.Fatalf("prov-b state = %s, want listed", state)
	}
	for i := 0; i < 2; i++ {
		f.refresh()
		if state := f.listing("prov-a").State; state != ListingListed {
			t.Fatalf("prov-a state after hang %d = %s, want listed while under the streak", i+1, state)
		}
	}
}

func TestB4AHundredProvidersRefreshWithinTheConcurrencyCap(t *testing.T) {
	apps := make([]string, 0, 100)
	for i := 0; i < 100; i++ {
		apps = append(apps, fmt.Sprintf("prov-%03d", i))
	}
	f := newB4Fixture(t, apps...)
	for _, app := range apps {
		f.srvs[app].slowInfo = 50 * time.Millisecond
	}
	start := time.Now()
	f.refresh()
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("a pass over 100 providers took %s, want the concurrency cap at work", elapsed)
	}
	for _, app := range apps {
		if got := f.listing(app).Rate.CPUKSecMicros; got != 100 {
			t.Fatalf("%s rate = %d, want the refreshed one", app, got)
		}
	}
}

func TestB4RowsFromTheEarlierVersionAreRefreshedFine(t *testing.T) {
	f := newB4Fixture(t, "prov-a")
	l := f.listing("prov-a")
	l.RefreshNote = "info failed: dial tcp boom"
	l.State = ListingSuspended
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	f.br.UnsetTrustedApp("prov-a")
	f.refresh()
	live := f.listing("prov-a")
	if live.State != ListingListed {
		t.Fatalf("a row written by the earlier version was not relisted: %s", live.State)
	}
	if live.RefreshNote != "" {
		t.Fatalf("the earlier version's free-text note survived a successful refresh: %q", live.RefreshNote)
	}
	if !f.br.trustsApp("prov-a") {
		t.Fatal("the listing written by the earlier version is not trusted after a successful refresh")
	}
}

func TestB4ADelistingDuringThePassSurvives(t *testing.T) {
	f := newB4Fixture(t, "prov-a", "prov-b")
	s := f.srvs["prov-b"]
	s.hangInfo = make(chan struct{})
	s.infoEntered = make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := f.br.RefreshListings(context.Background()); err != nil {
			f.t.Error(err)
		}
	}()
	<-s.infoEntered
	body := map[string]any{
		"app_id":     "prov-b",
		"chain_id":   16602,
		"expires_at": f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce":      "delist-prov-b",
		"registry":   f.br.Registry,
		"type":       DelistingTypeV1,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.br.HandleDelisting(context.Background(), "prov-b", raw, signBytesByKey(t, f.ownKey, raw))
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, resp, http.StatusOK)
	close(s.hangInfo)
	<-done
	l := f.listing("prov-b")
	if l.State != ListingRemoved {
		t.Fatalf("state after a delisting during the pass = %s", l.State)
	}
	if f.br.trustsApp("prov-b") {
		t.Fatal("a delisted provider is trusted again after the pass")
	}
}

func TestB4AResubmissionDuringThePassSurvives(t *testing.T) {
	f := newB4Fixture(t, "prov-a", "prov-b")
	f.br.insecureListings = true
	mirror := httptest.NewServer(newB4Server().handler())
	defer mirror.Close()
	s := f.srvs["prov-b"]
	s.hangInfo = make(chan struct{})
	s.infoEntered = make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := f.br.RefreshListings(context.Background()); err != nil {
			f.t.Error(err)
		}
	}()
	<-s.infoEntered
	body := map[string]any{
		"app_id":     "prov-b",
		"chain_id":   16602,
		"expires_at": f.br.Now().Add(5 * time.Minute).Unix(),
		"nonce":      strings.Repeat("c", 32),
		"payout":     "0x9999999999999999999999999999999999999999",
		"registry":   f.br.Registry,
		"type":       ListingTypeV1,
		"url":        mirror.URL,
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	assertCode(t, f.br.HandleListingSubmit(context.Background(), raw, signBytesByKey(t, f.ownKey, raw)), http.StatusOK)
	close(s.hangInfo)
	<-done
	l := f.listing("prov-b")
	if l.URL != mirror.URL {
		t.Fatalf("url after a resubmission during the pass = %s, want %s", l.URL, mirror.URL)
	}
	if l.Payout != "0x9999999999999999999999999999999999999999" {
		t.Fatalf("payout after a resubmission during the pass = %q", l.Payout)
	}
	if l.Nonce != strings.Repeat("c", 32) {
		t.Fatalf("nonce after a resubmission during the pass = %q", l.Nonce)
	}
	if l.State != ListingListed {
		t.Fatalf("state after a resubmission during the pass = %s", l.State)
	}
	if l.Rate.CPUKSecMicros != 100 {
		t.Fatalf("rate after a resubmission during the pass = %d, want the resubmitted one", l.Rate.CPUKSecMicros)
	}
	if !f.br.trustsApp("prov-b") {
		t.Fatal("the resubmitted provider is not trusted")
	}
}
