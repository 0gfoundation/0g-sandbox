package acctbroker

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"net/http"
	"net/http/httptest"
)

func TestL3AnOpenCreateSkipsSealedOnlyProviders(t *testing.T) {
	f := newUserFixture(t)
	ctx := context.Background()
	now := f.br.Now()
	sealed := &Listing{AppID: "prov-sealed",
		URL:           "https://sealed.example",
		Owner:         "0xowner",
		State:         ListingListed,
		SealedOnly:    true,
		BrokerAppID:   "broker-1",
		FirstListedAt: now.Unix() - 3600,
		CreatedAt:     now.Unix(),
		UpdatedAt:     now.Unix(),
		Rate:          appauth.Rate{CPUKSecMicros: 1, MemGBKSecMicros: 1, DiskGBKMinMicros: 1}}
	open := &Listing{AppID: "prov-open",
		URL:           "https://open.example",
		Owner:         "0xowner",
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: now.Unix() - 3600,
		CreatedAt:     now.Unix(),
		UpdatedAt:     now.Unix(),
		Rate:          appauth.Rate{CPUKSecMicros: 500, MemGBKSecMicros: 500, DiskGBKMinMicros: 500}}
	for _, l := range []*Listing{sealed,
		open} {
		if err := f.store.UpsertListing(ctx, l); err != nil {
			t.Fatal(err)
		}
		snaps := []SnapshotSize{{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}
		if _, err := f.store.ReplaceProviderSnapshots(ctx, l.AppID, snaps); err != nil {
			t.Fatal(err)
		}
	}
	gw := &l3Gateway{}
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create with one open provider answered %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["provider_app_id"] != "prov-open" {
		t.Fatalf("an open create went to %v, a sealed-only provider", resp["provider_app_id"])
	}
}

func TestR6RefreshReadsProviderSnapshots(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if f.prov1.snapshotHits.Load() < 1 {
		t.Fatalf("the broker never read /api/snapshots of prov-1: %d", f.prov1.snapshotHits.Load())
	}
	if f.prov2.snapshotHits.Load() < 1 {
		t.Fatalf("the broker never read /api/snapshots of prov-2: %d", f.prov2.snapshotHits.Load())
	}
}

func TestR6CreateNamesSnapshotOnly(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
}

func TestR6CreateWithoutSnapshotIsRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"name": "agent-1"})
	if code != http.StatusBadRequest {
		t.Fatalf("create without snapshot: code %d", code)
	}
	errMsg, _ := parsed["error"].(string)
	if !strings.Contains(errMsg, "snapshot") || !strings.Contains(errMsg, "size") {
		t.Fatalf("error message = %q", errMsg)
	}
}

func TestR6CreateRefusesTopLevelSizeFields(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, field := range []string{"cpu", "mem_gb", "disk_gb", "memory", "disk"} {
		code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", field: 2})
		if code != http.StatusBadRequest {
			t.Fatalf("%s: code %d", field, code)
		}
		errMsg, _ := parsed["error"].(string)
		if !strings.Contains(errMsg, "snapshot") || !strings.Contains(errMsg, "size") {
			t.Fatalf("%s: error message = %q", field, errMsg)
		}
	}
}

func TestR6CreatePlacesForwardedBodyWithoutSizeOrRoutingFields(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _, forwarded := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "name": "agent-1"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(forwarded), &got); err != nil {
		t.Fatal(err)
	}
	if got["snapshot"] != "agentdna-base" || got["name"] != "agent-1" {
		t.Fatalf("forwarded body lost user fields: %s", forwarded)
	}
	for _, field := range []string{"cpu", "mem_gb", "disk_gb", "memory", "disk", "provider_app_id", "providers", "max_rate", "size"} {
		if _, ok := got[field]; ok {
			t.Fatalf("forwarded body carries %s: %s", field, forwarded)
		}
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].CPU != 2 || orders[0].MemGB != 4 || orders[0].DiskGB != 10 {
		t.Fatalf("order size = %+v", orders)
	}
}

func TestR6CreateWithMatchingSizeSelectorIsPlaced(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base",
		"size": map[string]any{"cpu": 2, "mem_gb": 4, "disk_gb": 10}})
	if code != http.StatusOK {
		t.Fatalf("create with matching size: code %d", code)
	}
}

func TestR6CreateWithOtherSizeFindsNoProvider(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base",
		"size": map[string]any{"cpu": 4, "mem_gb": 8, "disk_gb": 10}})
	if code != http.StatusConflict || parsed["error"] != "no_provider" {
		t.Fatalf("create with other size: code %d body %v", code, parsed)
	}
	if r6Excluded(parsed)["snapshot"] != float64(2) {
		t.Fatalf("excluded counts = %v", r6Excluded(parsed))
	}
}

func TestR6CreateUnknownSnapshotCountsProviders(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "missing-snap"})
	if code != http.StatusConflict || parsed["error"] != "no_provider" {
		t.Fatalf("create with unknown snapshot: code %d body %v", code, parsed)
	}
	if r6Excluded(parsed)["snapshot"] != float64(2) {
		t.Fatalf("excluded counts = %v", r6Excluded(parsed))
	}
}

func TestR6CreateRoutesByOwnSizeCost(t *testing.T) {
	f := newUserFixture(t)
	r6SetSnaps(t, f.prov1, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 8, Mem: 8, Disk: 10}}))
	r6SetSnaps(t, f.prov2, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 1, Mem: 2, Disk: 10}}))
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
	if parsed["provider_app_id"] != "prov-2" {
		t.Fatalf("provider = %v", parsed["provider_app_id"])
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].ProviderAppID != "prov-2" ||
		orders[0].CPU != 1 || orders[0].MemGB != 2 || orders[0].DiskGB != 10 {
		t.Fatalf("order = %+v", orders)
	}
}

func TestR6CreateSizeMismatchQueuesDeleteAndAbandons(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerCpuDelta = 1
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusConflict || parsed["error"] != "size_mismatch" {
		t.Fatalf("size mismatch: code %d body %v", code, parsed)
	}
	sandbox, _ := parsed["sandbox"].(map[string]any)
	order, _ := parsed["order"].(map[string]any)
	if sandbox == nil || order == nil || sandbox["cpu"] != float64(3) || order["cpu"] != float64(2) {
		t.Fatalf("mismatch body = %v", parsed)
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SandboxID == "" {
		t.Fatalf("the mismatching sandbox is not queued for deletion: %+v", rows)
	}
	if f.prov1.deletes.Load() != 0 {
		t.Fatalf("the size check sent the delete itself: %d", f.prov1.deletes.Load())
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.prov1.deletes.Load() != 1 {
		t.Fatalf("mismatch delete not sent by the queue: %d", f.prov1.deletes.Load())
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders = %+v", orders)
	}
}

func TestR6CreateExcludesSnapshotsOutsideBounds(t *testing.T) {
	f := newUserFixture(t)
	r6SetSnaps(t, f.prov1, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 128, Mem: 4, Disk: 10}}))
	r6SetSnaps(t, f.prov2, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 2, Mem: 4, Disk: 10}}))
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1",
		"size": map[string]any{"cpu": 128, "mem_gb": 4, "disk_gb": 10}})
	if code != http.StatusConflict || parsed["error"] != "no_provider" {
		t.Fatalf("out-of-bounds snapshot: code %d body %v", code, parsed)
	}
	if r6Excluded(parsed)["snapshot"] != float64(1) {
		t.Fatalf("excluded counts = %v", r6Excluded(parsed))
	}
}

func TestR6CreateExcludesInactiveSnapshots(t *testing.T) {
	f := newUserFixture(t)
	r6SetSnaps(t, f.prov1, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "creating", CPU: 2, Mem: 4, Disk: 10}}))
	r6SetSnaps(t, f.prov2, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 2, Mem: 4, Disk: 10}}))
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusConflict {
		t.Fatalf("inactive snapshot: code %d", code)
	}
}

func TestR6RefreshKeepsAtMost500SnapshotsPerProvider(t *testing.T) {
	f := newUserFixture(t)
	entries := []fakeSnapshotEntry{}
	for i := 0; i < 600; i++ {
		entries = append(entries, fakeSnapshotEntry{Name: fmt.Sprintf("snap-%03d", i), State: "active", CPU: 2, Mem: 4, Disk: 10})
	}
	r6SetSnaps(t, f.prov1, r6SnapList(entries))
	r6SetSnaps(t, f.prov2, `[]`)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "snap-499", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("snapshot 499 not kept: code %d", code)
	}
	code2, _, _ := r6Create(t, f, map[string]any{"snapshot": "snap-550", "provider_app_id": "prov-1"})
	if code2 != http.StatusConflict {
		t.Fatalf("snapshot 550 kept past the cap: code %d", code2)
	}
}

func TestR7bEnvIsGoneFromTheDatabaseAfterSizeMismatch(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerCpuDelta = 1
	code, parsed := r7bCreateWithEnvMarker(t, f, nil)
	if code != http.StatusConflict || parsed["error"] != "size_mismatch" {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	r7bAssertNoEnvMarker(t, f, "size mismatch")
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

func TestB12WhatARepeatedCreatesAnswerMeans(t *testing.T) {
	idBody := `{"id":"sbx-table","cpu":2,"memory":4,"disk":10}`
	type row struct {
		name   string
		status int
		body   string
		err    error
		want   string
	}
	for _, r := range []row{
		{"200 with id", 200, idBody, nil, b12AbandonedWithDelete},
		{"201 with id", 201, idBody, nil, b12AbandonedWithDelete},
		{"202 with id", 202, idBody, nil, b12AbandonedWithDelete},
		{"200 without id", 200, `{"cpu":2}`, nil, b12TriedAgain},
		{"no answer", 0, "", fmt.Errorf("broken pipe"), b12TriedAgain},
		{"401", 401, `{}`, nil, b12TriedAgain},
		{"403", 403, `{}`, nil, b12TriedAgain},
		{"408", 408, `{}`, nil, b12TriedAgain},
		{"429", 429, `{}`, nil, b12TriedAgain},
		{"500", 500, `{}`, nil, b12TriedAgain},
		{"503", 503, `{}`, nil, b12TriedAgain},
		{"order_in_progress", 409, `{"error":"order_in_progress"}`, nil, b12TriedAgain},
		{"order_closed", 409, `{"error":"order_closed"}`, nil, b12Abandoned},
		{"rate_mismatch", 409, `{"error":"rate_mismatch","rate":{"cpu_ksec_micros":100,"mem_gb_ksec_micros":100,"disk_gb_kmin_micros":100}}`, nil, b12Abandoned},
		{"404", 404, `{"error":"not_found"}`, nil, b12Abandoned},
		{"a refusal 400", 400, `{"error":"boom"}`, nil, b12Abandoned},
		{"a refusal 413", 413, `{"error":"too_large"}`, nil, b12Abandoned},
		{"a refusal 422", 422, `{"error":"invalid"}`, nil, b12Abandoned},
	} {
		r := r
		t.Run(strings.ToLower(r.name), func(t *testing.T) {
			b12Row(t, r.status, r.body, r.err, r.want)
		})
	}
}

func TestB3CreateAgainstAHangingLookupAnswers503InTime(t *testing.T) {
	setLimit(t, &resolveWaitLimit, 400*time.Millisecond)
	f := newUserFixture(t)
	f.addListings()
	setLimit(t, &createCallLimit, 30*time.Second)
	res := &b3Resolver{hangFor: map[string]bool{"prov-1": true}}
	f.br.Resolver = res
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil {
		t.Fatal(err)
	} else {
		l.URL = "https://prov-1.example"
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	gw := NewGateway(f.br.Key, f.br.AppID, true)
	gw.SetPinSource(f.br.PinsForRoute)
	f.br.ProviderGateway = gw
	code := make(chan int, 1)
	go func() {
		body := createBody(f, func(b map[string]any) {
			b["provider_app_id"] = "prov-1"
		})
		path := "/api/sandbox"
		req, _ := http.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
		for k, v := range f.signUserReq(t, http.MethodPost, path, body, f.key) {
			req.Header.Set(k, v)
		}
		rec := httptestRecorder()
		f.br.Handler().ServeHTTP(rec, req)
		code <- rec.Code
	}()
	select {
	case c := <-code:
		if c != http.StatusServiceUnavailable {
			t.Fatalf("create against a hanging lookup answered %d, want 503", c)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the create against a hanging lookup never answered 503")
	}
}

func TestB6AFailedCreateSaysWhatEachProviderAnswered(t *testing.T) {
	code, parsed, body := b6TryProviders(t, func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-1" {
			return http.StatusServiceUnavailable, []byte(`{"error":"prov-1 is on fire"}`), nil
		}
		return 0, nil, fmt.Errorf("%w: dial refused", ErrRequestUnsent)
	})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d body %s", code, body)
	}
	if parsed["error"] != "create_failed" {
		t.Fatalf("body = %s", body)
	}
	b6WantTried(t, parsed, []map[string]any{
		{"provider_app_id": "prov-1", "status": float64(503), "error": "prov-1 is on fire"},
		{"provider_app_id": "prov-2", "status": float64(0), "error": ""},
	})
}

func TestB6AnUnansweredCreateIsStill504WithoutTried(t *testing.T) {
	code, parsed, body := b6TryProviders(t, func(c b9Call) (int, []byte, error) {
		return 0, nil, fmt.Errorf("%w: connection closed", ErrRequestUnanswered)
	})
	if code != http.StatusGatewayTimeout {
		t.Fatalf("code = %d body %s", code, body)
	}
	if parsed["error"] != "create_unanswered" {
		t.Fatalf("body = %s", body)
	}
	if parsed["provider_app_id"] != "prov-1" {
		t.Fatalf("body = %s", body)
	}
	if _, has := parsed["tried"]; has {
		t.Fatalf("an unanswered create must not carry tried: %s", body)
	}
}

func TestB8UnsealedCreateAnswersNoEnv(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerEnv.Store(b8AnswerEnv)
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	code, parsed, resp := b8Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("unsealed create: code %d body %s", code, resp)
	}
	if _, has := parsed["env"]; has {
		t.Fatalf("an unsealed create must not answer env: %s", resp)
	}
	b8AssertValuesAbsent(t, f, logs, "unsealed create", resp)
}

func TestB9CreateAnsweredAfterTheOldLimitSucceeds(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	slow := &b9SlowProvider{delay: 900 * time.Millisecond}
	addSlowListing(t, f, slow, "prov-slow")
	refreshWithSlow(t, f)
	setLimit(t, &otherCallLimit, 300*time.Millisecond)
	setLimit(t, &actionCallLimit, 300*time.Millisecond)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-slow"
	}), nil)
	if code != http.StatusOK {
		t.Fatalf("create answered within the limit: %d %s", code, body)
	}
	if got := slow.creates.Load(); got != 1 {
		t.Fatalf("the slow provider was called %d times, want 1", got)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].SandboxID != "sbx-slow" {
		t.Fatalf("orders: %+v", orders)
	}
}

func TestB9UnansweredCreateIs504AndTheReaperSettlesIt(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	oldCreate := createCallLimit
	createCallLimit = 400 * time.Millisecond
	t.Cleanup(func() { createCallLimit = oldCreate })
	slow := &b9SlowProvider{delay: 1200 * time.Millisecond}
	addSlowListing(t, f, slow, "prov-slow")
	refreshWithSlow(t, f)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-slow"
	}), nil)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("unanswered create: %d %s, want 504", code, body)
	}
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	if parsed["error"] != "create_unanswered" {
		t.Fatalf("unanswered create body: %s", body)
	}
	if parsed["provider_app_id"] != "prov-slow" {
		t.Fatalf("unanswered create must name its provider: %s", body)
	}
	if got := f.prov1.creates.Load() + f.prov2.creates.Load(); got != 0 {
		t.Fatalf("an unanswered create moved on: %d creates at other providers", got)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].SandboxID != "" || orders[0].State != OrderPlacing {
		t.Fatalf("the unanswered order must stay placing: %+v", orders)
	}
	forwards, _ := f.store.ListPlacingForwards(context.Background())
	if len(forwards) != 1 || forwards[0].OrderID != orders[0].ID {
		t.Fatalf("the unanswered order must keep its forward: %+v", forwards)
	}
	var claims int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM order_work_claims`).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Fatalf("claims left behind: %d", claims)
	}

	setLimit(t, &reaperQuietAfter, 900*time.Millisecond)
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	cl.advance(400 * time.Millisecond)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := slow.creates.Load(); got != 1 {
		t.Fatalf("the reaper did not leave the order alone until the window passed (creates: %d)", got)
	}
	createCallLimit = 20 * time.Second
	cl.advance(2 * time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := slow.creates.Load(); got != 2 {
		t.Fatalf("the reaper did not settle the order after its window (creates: %d)", got)
	}
	orders, _ = f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("the reaper did not abandon the order: %+v", orders)
	}
	forwards, _ = f.store.ListPlacingForwards(context.Background())
	if len(forwards) != 0 {
		t.Fatalf("the settled order kept its forward: %+v", forwards)
	}
}
