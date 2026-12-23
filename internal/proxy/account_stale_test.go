package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestAccountRoute_RestartCountsStalenessFromThePersistedFirstStart(t *testing.T) {
	f := newAccountRouteFixture(t, []daytona.Sandbox{labelledAccountSandbox("sb-a", "o-stale")})
	f.h.Account.MaxStaleSecs = 600
	if err := f.rdb.Set(context.Background(), "acct:report:started_at",
		time.Now().Add(-601*time.Second).Unix(), 0).Err(); err != nil {
		t.Fatal(err)
	}

	w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-stale"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a restart into an over-limit persisted first start with no successful report must answer 503 on create at once, got %d %s", w.Code, w.Body.String())
	}
	w = f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", []byte(`{}`), basePayload())
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("start must share the reporter's staleness rule and answer 503 at once, got %d %s", w.Code, w.Body.String())
	}
}

func TestAccountRoute_FreshPersistedStartAnswersCreateAndStart(t *testing.T) {
	f := newAccountRouteFixture(t, []daytona.Sandbox{labelledAccountSandbox("sb-a", "o-fresh")})
	f.h.Account.MaxStaleSecs = 600
	if err := f.rdb.Set(context.Background(), "acct:report:last_ok", time.Now().Unix(), 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := f.rdb.Set(context.Background(), "acct:report:started_at", time.Now().Unix(), 0).Err(); err != nil {
		t.Fatal(err)
	}

	w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", []byte(`{}`), startPayload())
	if w.Code != http.StatusOK {
		t.Fatalf("a fresh last_ok must admit start, got %d %s", w.Code, w.Body.String())
	}
}

func startPayload() map[string]any {
	p := basePayload()
	p["rate"] = accountTestRate
	return p
}

func TestAccountRoute_StartOnClosedOrderAnswersOrderClosed(t *testing.T) {
	f := newAccountRouteFixture(t, []daytona.Sandbox{labelledAccountSandbox("sb-a", "o-c")})
	led, _ := json.Marshal(orderLedger{OrderID: "o-c", SandboxID: "sb-a", State: orderStateClosed, ClosedAt: time.Now().Unix()})
	if err := f.rdb.Set(context.Background(), "acctorder:o-c", string(led), 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := f.rdb.Set(context.Background(), "acct:report:started_at", time.Now().Unix(), 0).Err(); err != nil {
		t.Fatal(err)
	}
	if w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", []byte(`{}`), startPayload()); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "order_closed") {
		t.Fatalf("start on a closed order must answer 409 order_closed, got %d %s", w.Code, w.Body.String())
	}
}
