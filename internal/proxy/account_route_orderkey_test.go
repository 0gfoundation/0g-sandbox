package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"go.uber.org/zap"
)

func labelledAccountSandbox(id, orderID string) daytona.Sandbox {
	return daytona.Sandbox{ID: id, State: "started", Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: orderID, rateLabel: "1000:2000:3000"}}
}

func TestAccountRoute_RepeatCreateOneHourLaterReturnsFirstSandbox(t *testing.T) {
	f := newAccountRouteFixture(t, []daytona.Sandbox{labelledAccountSandbox("sb-new", "o-1h")})
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-1h")); w.Code != http.StatusCreated {
		t.Fatalf("first create: %d %s", w.Code, w.Body.String())
	}
	f.mr.FastForward(time.Hour)
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-1h")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sb-new") {
		t.Fatalf("repeat create an hour later must return the first sandbox, got %d %s", w.Code, w.Body.String())
	}
	creates := 0
	for _, b := range *f.captured {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if _, ok := m["labels"].(map[string]any); ok {
				creates++
			}
		}
	}
	if creates != 1 {
		t.Errorf("one order must own one sandbox for its lifetime, saw %d Daytona creates", creates)
	}
}

func TestAccountRoute_RepeatCreateOneHourAfterDeleteAnswersOrderClosed(t *testing.T) {
	f := newAccountRouteFixture(t, []daytona.Sandbox{labelledAccountSandbox("sb-a", "o-del")})
	if err := f.h.Account.Ledger.Create(context.Background(), acctusage.Record{SandboxID: "sb-a", OrderID: "o-del", AccountID: "acc-1", Rate: "1000:2000:3000"}); err != nil {
		t.Fatal(err)
	}
	if w := f.do(t, http.MethodDelete, "/api/sandbox/sb-a", nil, basePayload()); w.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	closeOrderThroughSampler(t, f)
	f.mr.FastForward(time.Hour)
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-del")); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "order_closed") {
		t.Fatalf("repeat create an hour after delete must answer order_closed, got %d %s", w.Code, w.Body.String())
	}
	if ttl := f.mr.TTL("acctorder:o-del"); ttl < 29*24*time.Hour {
		t.Errorf("a closed order key must be kept for 30 days, TTL %v", ttl)
	}
}

func TestAccountRoute_CreatedOrderKeyHasNoTTL(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-live")); w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if ttl := f.mr.TTL("acctorder:o-live"); ttl != 0 {
		t.Errorf("a created order key lives until the sandbox is deleted, got TTL %v", ttl)
	}
}

func TestAccountRoute_InFlightOrderKeyExpiresAfterTenMinutes(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/sandbox", func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"sb-new"}`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	f := newAccountRouteFixtureRaw(t, srv, &[][]byte{})
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-flight"))
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		ttl := f.mr.TTL("acctorder:o-flight")
		mu.Unlock()
		if ttl > 0 {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("the in-flight order key never appeared")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if ttl := f.mr.TTL("acctorder:o-flight"); ttl > 10*time.Minute+5*time.Second {
		t.Errorf("an in-flight key must expire after ten minutes, TTL %v", ttl)
	}
	close(release)
	if w := <-done; w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if ttl := f.mr.TTL("acctorder:o-flight"); ttl != 0 {
		t.Errorf("a completed create must leave a durable order key, got TTL %v", ttl)
	}
}

type emptyLister struct{}

func (emptyLister) ListSandboxes(context.Context) ([]daytona.Sandbox, error) { return nil, nil }

type samplerClock struct{ t int64 }

func (c *samplerClock) Now() time.Time { return time.Unix(c.t, 0) }

func closeOrderThroughSampler(t *testing.T, f *accountRouteFixture) {
	t.Helper()
	now := time.Now().Unix()
	ledger := acctusage.NewLedger(f.rdb)
	sampler := acctusage.NewSampler(ledger, emptyLister{}, &samplerClock{t: now}, zap.NewNop(), nil)
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatalf("sampler tick: %v", err)
	}
}

type staticLister struct{ sbs []daytona.Sandbox }

func (l staticLister) ListSandboxes(context.Context) ([]daytona.Sandbox, error) { return l.sbs, nil }

func repairOrderKeyThroughSampler(t *testing.T, f *accountRouteFixture) {
	t.Helper()
	sampler := acctusage.NewSampler(acctusage.NewLedger(f.rdb), staticLister{[]daytona.Sandbox{labelledAccountSandbox("sb-x", "o-fix")}},
		&samplerClock{t: time.Now().Unix()}, zap.NewNop(), nil)
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatalf("sampler tick must repair the order key: %v", err)
	}
}

func TestAccountRoute_RepeatCreateAfterRepairReturnsTheFirstSandbox(t *testing.T) {
	f := newAccountRouteFixture(t, []daytona.Sandbox{labelledAccountSandbox("sb-x", "o-fix")})
	if err := f.h.Account.Ledger.Create(context.Background(), acctusage.Record{
		SandboxID: "sb-x", OrderID: "o-fix", AccountID: "acc-1", Rate: "1000:2000:3000"}); err != nil {
		t.Fatal(err)
	}
	led, _ := json.Marshal(orderLedger{OrderID: "o-fix", State: orderStateInFlight, SandboxID: "sb-x"})
	if err := f.rdb.Set(context.Background(), "acctorder:o-fix", string(led), 10*time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	f.mr.FastForward(15 * time.Minute)
	repairOrderKeyThroughSampler(t, f)
	creates := len(*f.captured)
	if w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-fix")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sb-x") {
		t.Fatalf("a repeat create after the repair must return the first sandbox, got %d %s", w.Code, w.Body.String())
	}
	if got := len(*f.captured) - creates; got != 0 {
		t.Errorf("no second sandbox may be created for one order, got %d", got)
	}
}
