package acctbroker

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
)

func TestR7bAPanicInARefresherChildDoesNotKillTheProcess(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateOrder(context.Background(), openOrder("ord-pan2", "prov-1", "sbx-pan2", "acc-1", "pr-1", "k-pan2")); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-pan2",
		Serve: true, RefreshedAt: 1700000000}); err != nil {
		t.Fatal(err)
	}
	br := &Broker{Store: store,
		AppID:    "broker-1",
		Accounts: r7bPanicAccount{},
		Now:      func() time.Time { return time.Unix(1700000900, 0) }}
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatalf("a child panic escaped the refresh pass: %v", err)
	}
}

func TestAR1CandidatesOfTwoHundredProvidersTakeTwoQueriesAndMilliseconds(t *testing.T) {
	f := newUserFixture(t)
	now := f.br.Now()
	base := appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}
	for i := 0; i < 200; i++ {
		appID := fmt.Sprintf("prov-%03d", i)
		l := &Listing{AppID: appID,
			URL:           f.srv1.URL,
			Owner:         strings.ToLower(f.ownerAddr.Hex()),
			State:         ListingListed,
			Rate:          base,
			BrokerAppID:   "broker-1",
			FirstListedAt: now.Unix() - 3600,
			CreatedAt:     now.Unix(),
			UpdatedAt:     now.Unix()}
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		snaps := []SnapshotSize{}
		for j := 0; j < 20; j++ {
			snaps = append(snaps, SnapshotSize{Name: fmt.Sprintf("snap-%02d", j), State: "active",
				CPU: 2, MemGB: 4, DiskGB: 10, ImageHash: ar1OtherImage})
		}
		snaps[3].ImageHash = ar1Image
		if _, err := f.store.ReplaceProviderSnapshots(context.Background(), appID, snaps); err != nil {
			t.Fatal(err)
		}
	}
	f.store.QueryCountReset()
	snaps, err := f.store.AllProviderSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	req := createRequest{ImageHash: ar1Image}
	cands, _, _ := f.br.candidates(context.Background(), req, snaps)
	if len(cands) != 200 {
		t.Fatalf("candidates = %d", len(cands))
	}
	if n := f.store.QueryCount(); n != 2 {
		t.Fatalf("queries = %d", n)
	}
	choose := func() error {
		f.br.candidates(context.Background(), req, snaps)
		return nil
	}
	if took := fastestOf(t, 10, choose); took > 20*time.Millisecond*busyMachine*raceSlowdown {
		t.Fatalf("choosing took %s", took)
	}
}

func TestAR8ListingsQueriesDoNotGrowWithProviders(t *testing.T) {
	f := newE4Fixture(t)
	ar8BudgetProviders(t, &f.e2Fixture, 200)
	f.store.QueryCountReset()
	rec := ar8Get(t, &f.e2Fixture, "/v1/listings")
	if rec.Code != http.StatusOK {
		t.Fatalf("listings: %d", rec.Code)
	}
	big := f.store.QueryCount()
	if took := ar8Fastest(t, func() *httptest.ResponseRecorder { return ar8Get(t, &f.e2Fixture, "/v1/listings") }); took > 200*time.Millisecond*busyMachine*raceSlowdown {
		t.Fatalf("listings took %s with 200 providers", took)
	}

	small := newE4Fixture(t)
	ar8BudgetProviders(t, &small.e2Fixture, 10)
	small.store.QueryCountReset()
	recSmall := ar8Get(t, &small.e2Fixture, "/v1/listings")
	if recSmall.Code != http.StatusOK {
		t.Fatalf("small listings: %d", recSmall.Code)
	}
	if n := small.store.QueryCount(); n != big {
		t.Fatalf("listings used %d queries with 10 providers and %d with 200", n, big)
	}
}

func TestB6ARateMismatchOnEveryCandidateTellsTheUserToLookAgain(t *testing.T) {
	mismatch := []byte(`{"error":"rate_mismatch","rate":{"cpu_ksec_micros":1,"mem_gb_ksec_micros":2,"disk_gb_kmin_micros":3}}`)
	code, parsed, body := b6TryProviders(t, func(c b9Call) (int, []byte, error) {
		return http.StatusConflict, mismatch, nil
	})
	if code != http.StatusConflict {
		t.Fatalf("code = %d body %s", code, body)
	}
	if parsed["error"] != "rate_mismatch" {
		t.Fatalf("body = %s", body)
	}
	b6WantTried(t, parsed, []map[string]any{
		{"provider_app_id": "prov-1", "status": float64(409), "error": "rate_mismatch"},
		{"provider_app_id": "prov-2", "status": float64(409), "error": "rate_mismatch"},
	})
	if gwCalls := parsed["tried"]; gwCalls == nil {
		t.Fatal("no tried list")
	}
	_ = appauth.Rate{}
}

func TestPriceListForEachState(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	e5SeedProvider(t, f, "p-listed", f.srv1.URL, ListingListed)
	e5SeedProvider(t, f, "p-susp", f.srv2.URL, ListingSuspended)
	e5SeedProvider(t, f, "p-pend", f.srv1.URL, ListingPending)
	e5SeedProvider(t, f, "p-stop", f.srv2.URL, ListingStopped)
	for app, admission := range map[string]ListingAdmission{"p-new": AdmissionPending, "p-refused": AdmissionStopped} {
		if err := f.store.UpsertListing(context.Background(), &Listing{AppID: app,
			URL:           f.srv1.URL,
			Owner:         strings.ToLower(f.ownerAddr.Hex()),
			State:         StateOf(admission, false),
			Admission:     admission,
			BrokerAppID:   "broker-1",
			FirstListedAt: 1,
			CreatedAt:     1,
			UpdatedAt:     1}); err != nil {
			t.Fatal(err)
		}
	}
	signer := common.HexToAddress("0x" + strings.Repeat("a7", 20))
	f.br.resolverMu.Lock()
	f.br.resolverCache["p-stop"] = resolvedApp{signer: signer, expiresAt: time.Unix(1, 0)}
	f.br.resolverMu.Unlock()
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "p-stop", []SnapshotSize{{Name: "small", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "p-listed",
		[]SnapshotSize{{Name: "small", CPU: 2, MemGB: 4, DiskGB: 10, ImageHash: "sha256:" + strings.Repeat("c", 64)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "p-susp", []SnapshotSize{{Name: "small", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
	resp, err := f.br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Listings []map[string]any `json:"listings"`
	}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		t.Fatal(err)
	}
	byApp := map[string]map[string]any{}
	for _, l := range parsed.Listings {
		byApp[l["app_id"].(string)] = l
	}
	for _, app := range []string{"p-new", "p-refused"} {
		if _, shown := byApp[app]; shown {
			t.Fatalf("%s was never let in and is on the price list", app)
		}
	}
	for app, state := range map[string]string{"p-pend": "pending", "p-stop": "stopped", "p-susp": "suspended"} {
		entry := byApp[app]
		if entry == nil || entry["state"] != state {
			t.Fatalf("%s was let in once and stands in the list as %v", app, entry)
		}
		if snaps, _ := entry["snapshots"].([]any); len(snaps) != 0 {
			t.Fatalf("%s shows snapshots: %v", app, snaps)
		}
	}
	if raw := string(resp); strings.Contains(raw, "operator asked") {
		t.Fatalf("the list tells everybody why an admin stopped a provider: %s", raw)
	}
	listed := byApp["p-listed"]
	if listed == nil {
		t.Fatal("a listed provider is missing from the price list")
	}
	if listed["owner"] != strings.ToLower(f.ownerAddr.Hex()) || listed["region"] != "eu-west" || listed["code"] != "provider 0.6.0" {
		t.Fatalf("listed entry %v", listed)
	}
	snaps, _ := listed["snapshots"].([]any)
	if len(snaps) != 1 {
		t.Fatalf("listed snapshots %v", listed["snapshots"])
	}
	sn, _ := snaps[0].(map[string]any)
	if sn["image_hash"] != "sha256:"+strings.Repeat("c", 64) {
		t.Fatalf("snapshot %v", sn)
	}
	if got := byApp["p-stop"]["signer"]; got != strings.ToLower(signer.Hex()) {
		t.Fatalf("the signer of a provider is %v", got)
	}
	if got := byApp["p-listed"]["signer"]; got != "" {
		t.Fatalf("a provider nobody has looked up yet has the signer %v", got)
	}
}

func TestNoFileNamesTheSignedListing(t *testing.T) {
	banned := []string{"X-Owner-" + "Signature", "0g-sandbox-" + "listing-v1", "0g-sandbox-" + "delisting-v1"}
	hits := []string{}
	filepath.WalkDir("../..", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, ".md") && !strings.HasSuffix(path, ".json") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		for _, b := range banned {
			if strings.Contains(string(raw), b) {
				hits = append(hits, fmt.Sprintf("%s names %s", path, b))
			}
		}
		return nil
	})
	if len(hits) > 0 {
		t.Fatalf("the signed listing is still named: %v", hits)
	}
}

func TestL3APriceTooBigToComputeIsNotCovered(t *testing.T) {
	f := newUserFixture(t)
	left := int64(1 << 62)
	verdict := Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: &left}}}
	cover := f.br.scopeCover(context.Background(), "acc-1", "", verdict, 123, false)
	if !cover.Short {
		t.Fatalf("a cost that does not compute was covered: %+v", cover)
	}
	if cover.Exact {
		t.Fatal("the refusal of an incomputable cost claims to be exact")
	}
}

func TestAChangedPriceIsStoredAtOnceAndTheUserLooksAgain(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.rate = appauth.Rate{CPUKSecMicros: 150, MemGBKSecMicros: 120, DiskGBKMinMicros: 110}
	f.prov1.failMode = "rate_mismatch"
	f.prov1.failN.Store(1)
	named := createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" })
	code, body := f.call(t, http.MethodPost, "/api/sandbox", named, nil)
	if code != http.StatusConflict || !strings.Contains(string(body), `"error":"rate_mismatch"`) || !strings.Contains(string(body), `"tried":[{"provider_app_id":"prov-1"`) {
		t.Fatalf("create at a changed price: %d %s", code, body)
	}
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil || l.Rate != f.prov1.rate {
		t.Fatalf("the stored price is %+v, %v", l.Rate, err)
	}
	code, body = f.call(t, http.MethodPost, "/api/sandbox", named, nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"cpu_ksec_micros":150`) {
		t.Fatalf("the next create: %d %s", code, body)
	}
}

func TestR7bMaxHourlyMicrosExcludesCostlyCandidates(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	rate := appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}
	hourly := appauth.HourlyCost(2, 4, 10, &rate)
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base",
		"max_hourly_micros": hourly - 1})
	if code != http.StatusConflict || parsed["error"] != "no_provider" {
		t.Fatalf("create under a too-low ceiling: code %d body %v", code, parsed)
	}
	if r6Excluded(parsed)["max_hourly"] != float64(2) {
		t.Fatalf("excluded counts = %v, want max_hourly=2", r6Excluded(parsed))
	}
}

func TestR7bCreateResponseCarriesSizeRateAndHourlyMicros(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	size, _ := parsed["size"].(map[string]any)
	if size == nil || size["cpu"] != float64(2) || size["mem_gb"] != float64(4) || size["disk_gb"] != float64(10) {
		t.Fatalf("create answer size = %v", parsed)
	}
	hourly := appauth.HourlyCost(2, 4, 10, &appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100})
	if parsed["hourly_micros"] != float64(hourly) {
		t.Fatalf("create answer hourly_micros = %v, want %d", parsed["hourly_micros"], hourly)
	}
	if parsed["rate"] == nil {
		t.Fatalf("create answer carries no rate: %v", parsed)
	}
}

func TestR7bListingsShowSnapshotsWithSizeAndHourlyMicros(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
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
				Name         string `json:"name"`
				CPU          int64  `json:"cpu"`
				MemGB        int64  `json:"mem_gb"`
				DiskGB       int64  `json:"disk_gb"`
				HourlyMicros int64  `json:"hourly_micros"`
			} `json:"snapshots"`
		} `json:"listings"`
	}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		t.Fatal(err)
	}
	hourly := appauth.HourlyCost(2, 4, 10, &appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100})
	found := false
	for _, l := range parsed.Listings {
		if l.AppID != "prov-1" {
			continue
		}
		found = true
		for _, sn := range l.Snapshots {
			if sn.Name == "agentdna-base" && sn.CPU == 2 && sn.MemGB == 4 && sn.DiskGB == 10 && sn.HourlyMicros == hourly {
				return
			}
		}
		t.Fatalf("prov-1 snapshots = %+v, want agentdna-base 2/4/10 with hourly %d", l.Snapshots, hourly)
	}
	if !found {
		t.Fatal("prov-1 missing from the public listings")
	}
}

func TestR7bCreateAcceptsMaxHourlyMicros(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["max_hourly_micros"] = 1_000_000_000_000
	}), nil)
	if code != http.StatusOK {
		t.Fatalf("create with max_hourly_micros: code %d body %s", code, resp)
	}
}

func TestTheAccountsOwnPageIsJSON(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	req := httptest.NewRequest(http.MethodGet, "/v1/account", nil)
	for name, value := range f.signUserReq(t, http.MethodGet, "/v1/account", []byte{}, f.key) {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Type"); rec.Code != http.StatusOK || got != "application/json" {
		t.Fatalf("%d %q", rec.Code, got)
	}
}

func TestB3HangingLookupAnswers503AndLeavesOtherProvidersAlone(t *testing.T) {
	setLimit(t, &resolveWaitLimit, 400*time.Millisecond)
	f := newHTTPUsageFixture(t)
	provSigner := crypto.PubkeyToAddress(f.provKey.PublicKey)
	prov2Key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	prov2Signer := crypto.PubkeyToAddress(prov2Key.PublicKey)
	res := &b3Resolver{hangFor: map[string]bool{"prov-1": true},
		signers: map[string]common.Address{"prov-1": provSigner, "prov-2": prov2Signer}}
	f.br.Resolver = res
	now := f.br.Now().Unix()
	at := now - 7200
	if err := f.store.UpsertListing(context.Background(), &Listing{AppID: "prov-2",
		URL:           "https://prov-2.example",
		Owner:         "0xowner2",
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: at,
		CreatedAt:     at,
		UpdatedAt:     at,
		Rate:          appauth.Rate{CPUKSecMicros: 1000, MemGBKSecMicros: 2000, DiskGBKMinMicros: 3000}}); err != nil {
		t.Fatal(err)
	}

	window := alignedNow() - 60
	hung := b3Raw(f, map[string]any{"window_start": window, "window_end": window + 60, "items": []map[string]any{}})
	answ := make(chan int, 1)
	go func() { answ <- b3Serve(f, f.provKey, "prov-1", 1, hung) }()
	other := b3Raw(f, map[string]any{"window_start": window, "window_end": window + 60, "items": []map[string]any{}})
	if code := b3Serve(f, prov2Key, "prov-2", 2, other); code != http.StatusOK {
		t.Fatalf("prov-2 heartbeat while prov-1's lookup hung: %d, want 200", code)
	}
	select {
	case code := <-answ:
		if code != http.StatusServiceUnavailable {
			t.Fatalf("the report of the provider whose lookup hangs answered %d, want 503", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the report of the provider whose lookup hangs never answered 503")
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
	setLimit(t, &checkTotalLimit, 300*time.Millisecond)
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
	f.refresh()
	if state := f.listing("prov-a").State; state != ListingListed {
		t.Fatalf("prov-a state after two hangs = %s, want listed", state)
	}
	f.refresh()
	if state := f.listing("prov-a").State; state != ListingSuspended {
		t.Fatalf("prov-a state after three hangs = %s, want suspended", state)
	}
}

func TestReapOneHangingProviderStarvesNoOtherProvider(t *testing.T) {
	f := newUserFixture(t)
	now := d24Providers(t, f, 200)
	ctx := context.Background()
	mk := func(id, prov string) {
		o := openOrder(id, prov, "", "acc-1", "pr-1", "key-1")
		o.State = OrderPlacing
		o.CreatedAt, o.UpdatedAt = now.Unix()-400, now.Unix()-400
		if err := f.store.CreateOrder(ctx, o); err != nil {
			t.Fatal(err)
		}
		if err := f.store.SavePlacingForward(ctx, id, prov, []byte(`{}`), []byte(`{}`), now.Unix()-400); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		mk(fmt.Sprintf("ord-h-%d", i), "prov-000")
	}
	for i := 1; i < 200; i++ {
		prov := fmt.Sprintf("prov-%03d", i)
		mk("ord-"+prov, prov)
	}
	var served atomic.Int64
	release := make(chan struct{})
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-000" {
			<-release
			return 0, nil, fmt.Errorf("timeout")
		}
		served.Add(1)
		return 503, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	f.br.PassDeadline = 10 * time.Second
	passDone := make(chan error, 1)
	start := time.Now()
	go func() { passDone <- f.br.ReapPlacingOrders(ctx) }()
	deadline := time.After(5 * time.Second)
	for {
		if got := served.Load(); got == 199 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("only %d of 199 other providers were reaped within 5s", served.Load())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if d := time.Since(start); d >= 5*time.Second {
		t.Fatalf("the other providers' reaping took %s", d)
	}
	close(release)
	<-passDone
}

func TestD3AnOversizedInfoAnswerFailsTheCall(t *testing.T) {
	var read atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/info" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Write([]byte(`{"sealed_only":false,"account":{"broker_app_id":"broker-1","rate":{"cpu_ksec_micros":100,"mem_gb_ksec_micros":1,"disk_gb_kmin_micros":1}},"padding":"`))
		buf := make([]byte, 128*1024)
		for i := range buf {
			buf[i] = 'x'
		}
		w.Write(buf)
		w.Write([]byte(`"}`))
	}))
	defer srv.Close()
	info := &HTTPInfoClient{Client: newD3Client(&read)}
	_, err := info.FetchInfo(context.Background(), srv.URL, nil)
	if err == nil {
		t.Fatal("an answer past the /api/info limit was accepted")
	}
	if err != nil && read.Load() == 0 {
		t.Fatal("FetchInfo read nothing before failing")
	}
	if n := read.Load(); n > 64*1024+1 {
		t.Fatalf("the oversized info answer read %d bytes, want no more than the limit", n)
	}
}

func TestD3AnEndlessProviderAnswerFailsTheCall(t *testing.T) {
	var read atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		d3Endless(w)
	}))
	defer srv.Close()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	gw := NewGateway(key, "broker-1", false)
	gw.client = newD3Client(&read)
	code, body, err := gw.Forward(context.Background(), &Listing{URL: srv.URL,
		AppID: "prov-1"}, http.MethodGet, "/api/sandbox/x", nil, nil)
	if err == nil {
		t.Fatalf("an endless provider answer returned code %d without an error, want a failed call", code)
	} else if code == 0 && len(body) > 0 {
		t.Fatalf("the endless provider answer returned %d bytes of body", len(body))
	}
	if n := read.Load(); n > providerAnswerLimit+1 {
		t.Fatalf("the endless provider answer read %d bytes, want no more than the limit", n)
	}
}
