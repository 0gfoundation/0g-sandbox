package proxy

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/redis/go-redis/v9"
)

func TestAccountRoute_StaleStoreReadErrorRefusesCreateAndStart(t *testing.T) {
	f := newAccountRouteFixture(t, []daytona.Sandbox{labelledAccountSandbox("sb-a", "o-r")})
	f.h.Account.MaxStaleSecs = 600
	f.h.Account.Ledger = acctBrokenLedger()
	if err := f.rdb.Set(context.Background(), "acct:report:started_at",
		time.Now().Add(-601*time.Second).Unix(), 0).Err(); err != nil {
		t.Fatal(err)
	}

	w := f.do(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-x"}`), createPayload("o-r"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("an unreadable stale store must refuse creates, got %d %s", w.Code, w.Body.String())
	}
	w = f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", []byte(`{}`), startPayload())
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("an unreadable stale store must refuse starts, got %d %s", w.Code, w.Body.String())
	}
}

func acctBrokenLedger() *acctusage.Ledger {
	return acctusage.NewLedger(redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 50 * time.Millisecond}))
}
