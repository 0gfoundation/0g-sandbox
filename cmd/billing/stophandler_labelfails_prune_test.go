package main

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"go.uber.org/zap"
)

func TestStopHandlerTerminalSandboxPrunesLabelFails(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.mu.Lock()
	mock.errIDs["sb-prune"] = true
	mock.acctIDs["sb-prune"] = true
	mock.mu.Unlock()

	prev := labelDecisionRetryDelay
	labelDecisionRetryDelay = 20 * time.Millisecond
	defer func() { labelDecisionRetryDelay = prev }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopCh := make(chan settler.StopSignal, 64)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))

	if err := rdb.Set(ctx, "stop:sandbox:sb-prune", "insufficient_balance", 0).Err(); err != nil {
		t.Fatal(err)
	}
	stopCh <- settler.StopSignal{SandboxID: "sb-prune", Reason: "insufficient_balance"}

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
	waitFor("a few failed label decisions", func() bool {
		return stopLabelFails.count("sb-prune") >= 3
	})

	mock.mu.Lock()
	delete(mock.errIDs, "sb-prune")
	mock.goneIDs["sb-prune"] = true
	mock.mu.Unlock()
	waitFor("the marker cleanup after the sandbox is gone", func() bool {
		n, err := rdb.Exists(ctx, "stop:sandbox:sb-prune").Result()
		return err == nil && n == 0
	})
	if got := stopLabelFails.count("sb-prune"); got != 0 {
		t.Fatalf("a terminal sandbox must not keep its in-memory label failure count, got %d", got)
	}
}
