package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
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

func ar8Get(t *testing.T, f *e2Fixture, path string) *httptest.ResponseRecorder {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec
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

type ar8HangInfo struct {
	inner InfoClient
	hangs map[string]bool
}

func (h *ar8HangInfo) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	if h.hangs[url] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.inner.FetchInfo(ctx, url, pins)
}

func (h *ar8HangInfo) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	if h.hangs[url] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.inner.FetchSnapshots(ctx, url, pins)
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

func TestAR8ThreeHundredStrangersKeepTheStoreAtTwoHundred(t *testing.T) {
	f := newE2Fixture(t)
	f.wired(t, "prov-admitted", true)
	for i := 0; i < 300; i++ {
		f.wired(t, fmt.Sprintf("storm-%03d", i), false)
	}
	var wg sync.WaitGroup
	for i := 0; i < 300; i++ {
		appID := fmt.Sprintf("storm-%03d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.post(t, appID, "https://"+appID+".example")
		}()
	}
	started := time.Now()
	if code, body := f.post(t, "prov-admitted", "https://prov-admitted.example"); code != http.StatusOK {
		t.Fatalf("the admitted provider's check-in: %d %v", code, body)
	}
	admittedElapsed := time.Since(started)
	wg.Wait()
	if admittedElapsed > 2*time.Second {
		t.Fatalf("the admitted provider waited %s behind the strangers", admittedElapsed)
	}
	rows, err := f.store.query(context.Background(), `SELECT COUNT(*) FROM listings WHERE admission='pending'`)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	rows.Next()
	rows.Scan(&n)
	rows.Close()
	if n > 200 {
		t.Fatalf("the store kept %d never-admitted providers", n)
	}
	if _, err := f.store.GetListing(context.Background(), "prov-admitted"); err != nil {
		t.Fatal("an admitted provider lost its row in the storm")
	}
}
