package alert

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

func newMemWebhook(t *testing.T, window time.Duration) (*Webhook, *atomic.Int32) {
	t.Helper()
	var received atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received.Add(1) }))
	t.Cleanup(srv.Close)
	return NewWebhook(srv.URL, "0xPROV", nil, window, zap.NewNop()), &received
}

func waitReceived(t *testing.T, received *atomic.Int32, want int32) {
	t.Helper()
	for range 200 {
		if received.Load() >= want {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if got := received.Load(); got != want {
		t.Fatalf("%d alerts were sent, want %d", got, want)
	}
}

func TestDedup_MemoryHoldsTheSameAlertForTheWindow(t *testing.T) {
	w, received := newMemWebhook(t, 300*time.Millisecond)
	refused := func(app string) {
		w.Notify(context.Background(), KindVoucherRejected, SeverityCritical, "rejected", map[string]any{"user": app, "provider": "0xPROV"})
	}
	began := time.Now()
	for range 3 {
		refused("0xAAA")
	}
	refused("0xBBB")
	waitReceived(t, received, 2)
	time.Sleep(time.Until(began.Add(350 * time.Millisecond)))
	refused("0xAAA")
	waitReceived(t, received, 3)
}

func TestDedup_EachAppAccountAndWorkerHasItsOwnWindow(t *testing.T) {
	for _, key := range []string{"order", "app", "account", "worker", "pass"} {
		t.Run(key, func(t *testing.T) {
			w, received := newMemWebhook(t, time.Hour)
			for _, who := range []string{"one", "two", "one", "two"} {
				w.Notify(context.Background(), KindListingSuspended, SeverityCritical, "suspended", map[string]any{key: who})
			}
			waitReceived(t, received, 2)
		})
	}
}

func TestDedup_MemoryWithoutAWindowHoldsNothing(t *testing.T) {
	w, received := newMemWebhook(t, 0)
	for range 3 {
		w.Notify(context.Background(), KindVoucherRejected, SeverityCritical, "rejected", map[string]any{"user": "0xAAA"})
	}
	waitReceived(t, received, 3)
}

func TestDedup_MemoryKeepsAtMostTenThousandKeys(t *testing.T) {
	w, _ := newMemWebhook(t, time.Hour)
	old := memDedupMaxKeys
	memDedupMaxKeys = 50
	t.Cleanup(func() { memDedupMaxKeys = old })
	ctx := context.Background()
	for i := 0; i < 80; i++ {
		w.Notify(ctx, KindVoucherRejected, SeverityCritical, "rejected",
			map[string]any{"user": userN(i), "provider": "0xPROV"})
	}
	w.memDedupMu.Lock()
	defer w.memDedupMu.Unlock()
	if len(w.memDedupKeys) > 50 {
		t.Fatalf("memory dedup kept %d keys, want at most %d", len(w.memDedupKeys), memDedupMaxKeys)
	}
}

func userN(i int) string {
	const digits = "0123456789abcdef"
	out := []byte("0x")
	for shift := 40; shift >= 0; shift -= 4 {
		out = append(out, digits[(i>>uint(shift))&0xf])
	}
	return string(out)
}
