package acctusage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestAnEmptyReportNamesAWindowThatEndedAtLeastSixtySecondsAgo(t *testing.T) {
	const ahead = 30
	var mu sync.Mutex
	var rejected []int64
	cp := &fakeClock{t: anchor}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body reportBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if body.WindowEnd > cp.t-ahead+5 {
			mu.Lock()
			rejected = append(rejected, body.WindowEnd)
			mu.Unlock()
			w.WriteHeader(425)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"sandboxes":{}}`))
	}))
	t.Cleanup(srv.Close)

	f := newReporterFixture(t, srv.URL)
	f.reporter.deps.Now = func() time.Time { return time.Unix(cp.t, 0) }

	base := anchor - (anchor % WindowSeconds)
	for second := int64(0); second < 60; second++ {
		cp.t = base + ahead + second
		if err := f.reporter.report(context.Background()); err != nil {
			t.Fatalf("tick at provider second %d: %v", second, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(rejected) > 0 {
		t.Fatalf("a provider clock %d s ahead must never get 425, rejected window ends %v", ahead, rejected[0])
	}
}
