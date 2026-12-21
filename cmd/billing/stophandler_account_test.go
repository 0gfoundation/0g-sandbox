package main

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"go.uber.org/zap"
)

func TestRunStopHandler_AccountSandboxNeverArchived(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.acctIDs["sb-acct"] = true
	bg := context.Background()
	rdb.Set(bg, "stop:sandbox:sb-acct", "unknown_order", 0) //nolint:errcheck
	rdb.Set(bg, "billing:compute:sb-acct", "session", 0)    //nolint:errcheck
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)

	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, stopHooks{keep: map[string]bool{"broker_unreachable": true}})

	stopCh <- settler.StopSignal{SandboxID: "sb-acct", Reason: "unknown_order"}

	waitKeyGone(t, rdb, "stop:sandbox:sb-acct", 3*time.Second)
	mock.mu.Lock()
	_, archived := mock.archived["sb-acct"]
	stopped := len(mock.stopped)
	mock.mu.Unlock()
	if archived {
		t.Fatal("an account-route stop archived the sandbox")
	}
	if stopped != 1 {
		t.Fatalf("want the sandbox stopped exactly once, got %d", stopped)
	}
}
