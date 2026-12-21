package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"go.uber.org/zap"
)

type messageAlerter struct {
	mu       sync.Mutex
	messages []string
}

func (a *messageAlerter) Notify(_ context.Context, _ alert.Kind, _ alert.Severity, message string, _ map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.messages = append(a.messages, message)
}

func (a *messageAlerter) snapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.messages...)
}

func TestStopHandlerGiveUpRemovesMarkerAndNextStopIsProcessed(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.mu.Lock()
	mock.errIDs["sb-giveup"] = true
	mock.acctIDs["sb-giveup"] = true
	mock.mu.Unlock()

	prev := labelDecisionRetryDelay
	labelDecisionRetryDelay = 20 * time.Millisecond
	defer func() { labelDecisionRetryDelay = prev }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopCh := make(chan settler.StopSignal, 64)
	alerts := &messageAlerter{}
	go runStopHandler(ctx, stopCh, mock.client(), rdb, alerts, zap.NewNop(), nil, productionStopHooks(true))

	if err := rdb.Set(ctx, "stop:sandbox:sb-giveup", "insufficient_balance", 0).Err(); err != nil {
		t.Fatal(err)
	}
	stopCh <- settler.StopSignal{SandboxID: "sb-giveup", Reason: "insufficient_balance"}

	waitFor := func(desc string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", desc)
	}
	waitFor("the give-up alert", func() bool {
		for _, m := range alerts.snapshot() {
			if strings.Contains(m, "ten times in a row") {
				return true
			}
		}
		return false
	})

	n, err := rdb.Exists(ctx, "stop:sandbox:sb-giveup").Result()
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("giving up must remove the stop marker so the next stop signal starts afresh")
	}
	notified := false
	for _, m := range alerts.snapshot() {
		if strings.Contains(m, "ten times in a row") {
			notified = true
			if !strings.Contains(m, "marker was removed") {
				t.Fatalf("the give-up alert must say the marker was removed, got %q", m)
			}
		}
	}
	if !notified {
		t.Fatal("the give-up alert must be raised")
	}

	mock.mu.Lock()
	delete(mock.errIDs, "sb-giveup")
	mock.mu.Unlock()
	if err := settler.QueueStop(ctx, rdb, stopCh, "sb-giveup", "order_closed", zap.NewNop()); err != nil {
		t.Fatal(err)
	}
	waitFor("the new stop to be processed", func() bool {
		for _, id := range mock.stoppedIDs() {
			if id == "sb-giveup" {
				return true
			}
		}
		return false
	})
}
