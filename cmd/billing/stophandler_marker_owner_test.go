package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"go.uber.org/zap"
)

func TestGiveUpDoesNotRemoveANewerSignalsMarker(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.mu.Lock()
	mock.errIDs["sb-race"] = true
	mock.acctIDs["sb-race"] = true
	mock.onStop = func() {
		if stopLabelFails.count("sb-race") == labelDecisionMaxTries-1 {
			rdb.Set(context.Background(), "stop:sandbox:sb-race", "insufficient_balance|token-new", 0)
		}
	}
	mock.mu.Unlock()

	hooks := productionStopHooks(true)
	hooks.labelRetryDelay = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopCh := make(chan settler.StopSignal, 64)
	alerts := &messageAlerter{}
	go runStopHandler(ctx, stopCh, mock.client(), rdb, alerts, zap.NewNop(), nil, hooks)

	markerKey := "stop:sandbox:sb-race"
	if err := rdb.Set(ctx, markerKey, "insufficient_balance|token-old", 0).Err(); err != nil {
		t.Fatal(err)
	}
	stopCh <- settler.StopSignal{SandboxID: "sb-race", Reason: "insufficient_balance", Token: "token-old"}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		gaveUp := false
		for _, m := range alerts.snapshot() {
			if strings.Contains(m, "ten times in a row") {
				gaveUp = true
			}
		}
		if gaveUp {
			break
		}
		time.Sleep(20 * time.Millisecond)
		if n, _ := rdb.Exists(ctx, markerKey).Result(); n == 0 {
			t.Fatal("the first chain's give-up must not remove the marker a newer signal wrote")
		}
	}

	v, err := rdb.Get(ctx, markerKey).Result()
	if err != nil || v != "insufficient_balance|token-new" {
		t.Fatalf("the marker of the newer signal must outlive the first chain's give-up, got %q err=%v", v, err)
	}
	if len(alerts.snapshot()) == 0 {
		t.Fatal("the first chain never gave up")
	}
}
