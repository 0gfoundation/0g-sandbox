package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

func giveUpOutcomeFixture(t *testing.T, markerValue, replacedInTheLastTry string) (*redis.Client, *messageAlerter, chan settler.StopSignal, *waitForHelper) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	mock := newMockDaytona(t)
	mock.mu.Lock()
	mock.errIDs["sb-outcome"] = true
	mock.acctIDs["sb-outcome"] = true
	mock.onStop = func() {
		if stopLabelFails.count("sb-outcome") == labelDecisionMaxTries-1 && replacedInTheLastTry != "" {
			rdb.Set(context.Background(), "stop:sandbox:sb-outcome", replacedInTheLastTry, 0)
		}
	}
	mock.mu.Unlock()

	hooks := productionStopHooks(true)
	hooks.labelRetryDelay = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stopCh := make(chan settler.StopSignal, 64)
	alerts := &messageAlerter{}
	go runStopHandler(ctx, stopCh, mock.client(), rdb, alerts, zap.NewNop(), nil, hooks)

	if err := rdb.Set(ctx, "stop:sandbox:sb-outcome", markerValue, 0).Err(); err != nil {
		t.Fatal(err)
	}
	w := &waitForHelper{alerts: alerts}
	return rdb, alerts, stopCh, w
}

type waitForHelper struct {
	alerts *messageAlerter
}

func (w *waitForHelper) gaveUp(t *testing.T) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		for _, m := range w.alerts.snapshot() {
			if strings.Contains(m, "ten times in a row") {
				return m
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the give-up alert")
	return ""
}

func TestGiveUpSaysTheMarkerWasLeftToANewerSignal(t *testing.T) {
	rdb, _, stopCh, w := giveUpOutcomeFixture(t, "insufficient_balance|thistoken", "insufficient_balance|newertoken")
	stopCh <- settler.StopSignal{SandboxID: "sb-outcome", Reason: "insufficient_balance", Token: "thistoken"}

	msg := w.gaveUp(t)
	if !strings.Contains(msg, "newer signal") || !strings.Contains(msg, "left in place") {
		t.Fatalf("the give-up alert must say the marker was left to a newer signal, got %q", msg)
	}
	if strings.Contains(msg, "was removed") {
		t.Fatalf("the give-up alert must not claim the marker was removed, got %q", msg)
	}
	n, err := rdb.Exists(context.Background(), "stop:sandbox:sb-outcome").Result()
	if err != nil || n != 1 {
		t.Fatalf("the marker of a newer signal must stay, got exists=%d err=%v", n, err)
	}
}

func TestGiveUpSaysTheMarkerStoreErrored(t *testing.T) {
	rdb, _, stopCh, w := giveUpOutcomeFixture(t, "insufficient_balance|thistoken", "")
	if err := rdb.Close(); err != nil {
		t.Fatal(err)
	}
	stopCh <- settler.StopSignal{SandboxID: "sb-outcome", Reason: "insufficient_balance", Token: "thistoken"}

	msg := w.gaveUp(t)
	if !strings.Contains(msg, "store") {
		t.Fatalf("the give-up alert must say the marker store errored, got %q", msg)
	}
	if strings.Contains(msg, "newer signal") || strings.Contains(msg, "was removed") {
		t.Fatalf("the give-up alert must not claim a newer signal or a removal, got %q", msg)
	}
}
