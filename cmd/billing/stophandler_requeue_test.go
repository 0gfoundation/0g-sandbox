package main

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

func TestStopHandlerRequeuesUndecidableChainSandbox(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.mu.Lock()
	mock.errNTimes["sb-chain"] = 3
	mock.mu.Unlock()

	prev := labelDecisionRetryDelay
	labelDecisionRetryDelay = 50 * time.Millisecond
	defer func() { labelDecisionRetryDelay = prev }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopCh := make(chan settler.StopSignal, 8)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks())
	stopCh <- settler.StopSignal{SandboxID: "sb-chain", Reason: "insufficient_balance"}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		_, archived := mock.archived["sb-chain"]
		mock.mu.Unlock()
		if archived {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("a chain sandbox whose account check could not be decided must be re-queued and archived as on main")
}
