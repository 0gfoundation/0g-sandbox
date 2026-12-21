package main

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/0gfoundation/0g-sandbox/internal/usage"
	"go.uber.org/zap"
)

func productionStopHooks() stopHooks {
	return stopHooks{keep: map[string]bool{usage.ReasonDiskOverSize: true}}
}

func TestRunStopHandler_AccountSandboxStopOnlyEveryReason(t *testing.T) {
	for _, reason := range []string{"unknown_order", "spec_mismatch", "broker_unreachable", "order_closed"} {
		t.Run(reason, func(t *testing.T) {
			rdb := newTestRedis(t)
			mock := newMockDaytona(t)
			mock.acctIDs["sb-acct"] = true
			bg := context.Background()
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			stopCh := make(chan settler.StopSignal, 4)
			go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks())
			stopCh <- settler.StopSignal{SandboxID: "sb-acct", Reason: reason}
			waitKeyGone(t, rdb, "stop:sandbox:sb-acct", 3*time.Second)
			mock.mu.Lock()
			_, archived := mock.archived["sb-acct"]
			mock.mu.Unlock()
			if archived {
				t.Fatal("an account-route stop archived the sandbox")
			}
		})
	}
}

func TestRunStopHandler_AccountDecisionRetriedOnLookupError(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.acctIDs["sb-acct"] = true
	mock.errIDs["sb-acct"] = true
	bg := context.Background()
	if err := rdb.Set(bg, "stop:sandbox:sb-acct", "unknown_order", 0).Err(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks())

	stopCh <- settler.StopSignal{SandboxID: "sb-acct", Reason: "unknown_order"}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		stopped := len(mock.stopped)
		_, archived := mock.archived["sb-acct"]
		mock.mu.Unlock()
		if stopped >= 1 {
			if archived {
				t.Fatal("a failed lookup must not archive")
			}
			if n, _ := rdb.Exists(bg, "stop:sandbox:sb-acct").Result(); n != 1 {
				t.Fatal("a failed lookup must keep the stop marker so the decision is retried")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the stop was never issued")
}

func TestRunStopHandler_ChainReasonArchives(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	bg := context.Background()
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks())
	stopCh <- settler.StopSignal{SandboxID: "sb-chain", Reason: "insufficient_balance"}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		_, archived := mock.archived["sb-chain"]
		mock.mu.Unlock()
		if archived {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("a chain sandbox with an insufficient-balance stop must be archived")
}
