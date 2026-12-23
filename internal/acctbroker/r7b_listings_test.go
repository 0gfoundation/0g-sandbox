package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
)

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

func newR7bListingServer(t *testing.T, appID string, rate int64, snaps string) *r7bListingServer {
	t.Helper()
	s := &r7bListingServer{appID: appID}
	s.rate.Store(rate)
	s.snaps.Store(snaps)
	return s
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

type r7bListingsFixture struct {
	t     *testing.T
	store *SQLiteStore
	br    *Broker
	srvA  *r7bListingServer
	srvB  *r7bListingServer
	srvC  *r7bListingServer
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
	br := &Broker{
		Store: store, AppID: "broker-1", ChainID: 16602,
		Registry: "0x1234567890123456789012345678901234567890",
		Resolver: resolver, MaxItemAge: 3600, Accounts: &httpStubAccount{},
		Now:        func() time.Time { return time.Unix(1800000000, 0) },
		InfoClient: &HTTPInfoClient{Client: &http.Client{Timeout: 12 * time.Second}},
		OwnerReader: &fakeRegistry{owners: map[string]common.Address{
			"prov-a": owner, "prov-b": owner, "prov-c": owner,
		}},
	}
	br.ownerCacheTTL = 0
	br.Approved = e2ApprovedList(t)
	br.CodeReader = &e2Code{running: e2RunningGood()}
	for _, s := range servers {
		l := &Listing{AppID: s.appID, URL: s.url, Registry: br.Registry, ChainID: br.ChainID,
			Owner: strings.ToLower(owner.Hex()), Nonce: s.appID, ExpiresAt: time.Now().Add(time.Hour).Unix(),
			State: ListingListed, Rate: appauth.Rate{CPUKSecMicros: 1, MemGBKSecMicros: 1, DiskGBKMinMicros: 1},
			BrokerAppID: "broker-1", FirstListedAt: 1, CreatedAt: 1, UpdatedAt: 1}
		if err := store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		if applied, err := store.AdmitListing(context.Background(), s.appID, "0xadmin", strings.ToLower(owner.Hex()), 1); err != nil || !applied {
			t.Fatal(applied, err)
		}
	}
	return &r7bListingsFixture{t: t, store: store, br: br, srvA: srvA, srvB: srvB, srvC: srvC}
}

func r7bRefreshedRates(t *testing.T, f *r7bListingsFixture) map[string]int64 {
	t.Helper()
	return r7bRefreshedRatesAfter(t, f, 1)
}

func r7bRefreshedRatesAfter(t *testing.T, f *r7bListingsFixture, passes int) map[string]int64 {
	t.Helper()
	for i := 0; i < passes; i++ {
		if err := f.br.RefreshListings(context.Background()); err != nil {
			t.Fatalf("RefreshListings returned %v", err)
		}
	}
	out := map[string]int64{}
	for _, appID := range []string{"prov-a", "prov-b", "prov-c"} {
		l, err := f.store.GetListing(context.Background(), appID)
		if err != nil {
			t.Fatal(err)
		}
		out[appID] = l.Rate.CPUKSecMicros
		out[appID+"_state"] = int64(0)
		if l.State == ListingSuspended {
			out[appID+"_state"] = 1
		}
	}
	return out
}

func TestR7bOneProvidersDuplicateNamesDoNotFreezeThePass(t *testing.T) {
	f := newR7bListingsFixture(t)
	f.srvB.snaps.Store(`[{"name":"dup","state":"active","cpu":2,"mem":4,"disk":10},
		{"name":"dup","state":"active","cpu":8,"mem":8,"disk":10},
		{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10}]`)
	f.srvA.rate.Store(111)
	f.srvC.rate.Store(333)
	rates := r7bRefreshedRates(t, f)
	if rates["prov-a"] != 111 || rates["prov-c"] != 333 {
		t.Fatalf("a duplicate snapshot list froze the pass for its neighbours: %v", rates)
	}
	if rates["prov-b"] != 200 || rates["prov-b_state"] == 1 {
		t.Fatalf("the duplicate-listing provider was suspended: %v", rates)
	}
	snaps, err := f.store.AllProviderSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snaps["prov-b"]["dup"].CPU != 2 {
		t.Fatalf("the duplicate did not keep the first entry: %v", snaps["prov-b"])
	}
	f.srvB.failList.Store(true)
	f.srvA.rate.Store(222)
	f.srvC.rate.Store(444)
	rates = r7bRefreshedRates(t, f)
	if rates["prov-a"] != 222 || rates["prov-c"] != 444 {
		t.Fatalf("a failing snapshot list after duplicates still froze the pass for its neighbours: %v", rates)
	}
	if rates["prov-b_state"] != 0 || rates["prov-b"] != 200 {
		t.Fatalf("one failing list changed the suspended listing before three failures: %v", rates)
	}
}

func TestR7bOneProvidersFailingListSuspendsOnlyIt(t *testing.T) {
	f := newR7bListingsFixture(t)
	f.srvA.rate.Store(111)
	f.srvC.rate.Store(333)
	rates := r7bRefreshedRates(t, f)
	if rates["prov-a"] != 111 || rates["prov-c"] != 333 {
		t.Fatalf("the first pass did not refresh the neighbours: %v", rates)
	}
	if !f.br.trustsApp("prov-b") {
		t.Fatal("the healthy listing was not trusted after the first pass")
	}
	f.srvB.failList.Store(true)
	f.srvA.rate.Store(222)
	rates = r7bRefreshedRates(t, f)
	if rates["prov-a"] != 222 {
		t.Fatalf("a failing snapshot list froze the pass for its neighbours: %v", rates)
	}
	if rates["prov-b_state"] != 0 {
		t.Fatalf("one failing list suspended the listing before three failures in a row: %v", rates)
	}
	if !f.br.trustsApp("prov-b") {
		t.Fatal("a listing kept listed after one failure is no longer trusted")
	}
	r7bRefreshedRates(t, f)
	rates = r7bRefreshedRates(t, f)
	if rates["prov-b_state"] != 1 {
		t.Fatalf("the failing listing was not suspended on the third failure: %v", rates)
	}
	if f.br.trustsApp("prov-b") {
		t.Fatal("a suspended listing is still trusted")
	}
	f.srvB.failList.Store(false)
	f.srvA.rate.Store(555)
	rates = r7bRefreshedRates(t, f)
	if rates["prov-a"] != 555 {
		t.Fatalf("a recovered neighbour was not refreshed: %v", rates)
	}
	if rates["prov-b_state"] != 0 {
		t.Fatalf("the failing listing did not return with the first success: %v", rates)
	}
	if !f.br.trustsApp("prov-b") {
		t.Fatal("the recovered listing is not trusted again")
	}
}

func TestR7bAnOversizedSnapshotListSuspendsOnlyThatListing(t *testing.T) {
	f := newR7bListingsFixture(t)
	f.srvB.oversize.Store(true)
	f.srvA.rate.Store(111)
	f.srvC.rate.Store(333)
	rates := r7bRefreshedRates(t, f)
	if rates["prov-b_state"] != 0 {
		t.Fatalf("one oversized list suspended the listing before three failures in a row: %v", rates)
	}
	if rates["prov-a"] != 111 || rates["prov-c"] != 333 {
		t.Fatalf("the oversized list froze the pass for its neighbours: %v", rates)
	}
	r7bRefreshedRates(t, f)
	rates = r7bRefreshedRates(t, f)
	if rates["prov-b_state"] != 1 {
		t.Fatalf("the oversized listing was not suspended on the third failure: %v", rates)
	}
	if rates["prov-a"] != 111 || rates["prov-c"] != 333 {
		t.Fatalf("the oversized list froze the pass for its neighbours: %v", rates)
	}
}

func TestR7bRefreshNoteCountsDuplicatesAndTruncation(t *testing.T) {
	f := newR7bListingsFixture(t)
	entries := `[{"name":"dup","state":"active","cpu":2,"mem":4,"disk":10},{"name":"dup","state":"active","cpu":4,"mem":4,"disk":10}`
	for i := 0; i < 560; i++ {
		entries += fmt.Sprintf(`,{"name":"snap-%03d","state":"active","cpu":1,"mem":1,"disk":1}`, i)
	}
	entries += `]`
	f.srvB.snaps.Store(entries)
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	resp, err := f.br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Listings []struct {
			AppID     string `json:"app_id"`
			Snapshots []struct {
				Name string `json:"name"`
			} `json:"snapshots"`
		} `json:"listings"`
	}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, l := range parsed.Listings {
		if l.AppID != "prov-b" {
			continue
		}
		if len(l.Snapshots) != 500 {
			t.Fatalf("prov-b shows %d snapshots, want the list capped at 500", len(l.Snapshots))
		}
		dups := 0
		for _, sn := range l.Snapshots {
			if sn.Name == "dup" {
				dups++
			}
		}
		if dups != 1 {
			t.Fatalf("the duplicate was kept %d times, want once", dups)
		}
		return
	}
	t.Fatal("prov-b is missing from the public listings")
}

func TestR7bMoreThan500ActiveSnapshotsKeepTheFirst500ByName(t *testing.T) {
	f := newR7bListingsFixture(t)
	entries := `[{"name":"snap-560","state":"active","cpu":2,"mem":4,"disk":10}`
	for i := 0; i < 560; i++ {
		entries += fmt.Sprintf(`,{"name":"snap-%03d","state":"active","cpu":1,"mem":1,"disk":1}`, i)
	}
	entries += `]`
	f.srvB.snaps.Store(entries)
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	snaps, err := f.store.AllProviderSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps["prov-b"]) != 500 {
		t.Fatalf("kept %d snapshots, want the first 500 by name", len(snaps["prov-b"]))
	}
	for _, name := range []string{"snap-500", "snap-550", "snap-560"} {
		if _, has := snaps["prov-b"][name]; has {
			t.Fatalf("%s was kept past the first 500 by name", name)
		}
	}
	if _, has := snaps["prov-b"]["snap-498"]; !has {
		t.Fatal("snap-498 was truncated although it is within the first 500 by name")
	}
}

func TestR7bTheSnapshotCallIsLimitedToItsTenSeconds(t *testing.T) {
	setLimit(t, &providerReadLimit, 300*time.Millisecond)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/snapshots" {
			<-r.Context().Done()
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	info := &HTTPInfoClient{}
	start := time.Now()
	if _, err := info.FetchSnapshots(context.Background(), srv.URL, nil); err == nil {
		t.Fatal("a hanging snapshot call came back without an error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a hanging snapshot call took %s, want the provider read limit", elapsed)
	}
	if _, err := info.FetchInfo(context.Background(), srv.URL, nil); err == nil {
		t.Fatal("a hanging info call came back without an error")
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("a hanging info call took %s, want the provider read limit", elapsed)
	}
}

func TestR7bASlowSnapshotListSuspendsOnlyThatListing(t *testing.T) {
	setLimit(t, &providerReadLimit, 500*time.Millisecond)
	f := newR7bListingsFixture(t)
	f.br.InfoClient = &HTTPInfoClient{}
	f.srvB.slowList.Store(true)
	f.srvA.rate.Store(111)
	f.srvC.rate.Store(333)
	rates := r7bRefreshedRatesAfter(t, f, 3)
	if rates["prov-b_state"] != 1 {
		t.Fatalf("the slow listing was not suspended: %v", rates)
	}
	if rates["prov-a"] != 111 || rates["prov-c"] != 333 {
		t.Fatalf("the slow list froze the pass for its neighbours: %v", rates)
	}
}
