package main

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"go.uber.org/zap"
)

type listAlerter struct {
	mu    sync.Mutex
	kinds []string
}

func (a *listAlerter) Notify(_ context.Context, kind alert.Kind, _ alert.Severity, _ string, _ map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, string(kind))
}

func (a *listAlerter) snapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.kinds...)
}

func TestStopHandlerStopsRequeueingAfterTenTries(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.mu.Lock()
	mock.errIDs["sb-cap"] = true
	mock.mu.Unlock()

	prev := labelDecisionRetryDelay
	labelDecisionRetryDelay = 20 * time.Millisecond
	defer func() { labelDecisionRetryDelay = prev }()

	alerts := &listAlerter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopCh := make(chan settler.StopSignal, 64)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, alerts, zap.NewNop(), nil, productionStopHooks(true))
	stopCh <- settler.StopSignal{SandboxID: "sb-cap", Reason: "insufficient_balance"}

	deadline := time.Now().Add(30 * time.Second)
	found := false
	for time.Now().Before(deadline) {
		for _, k := range alerts.snapshot() {
			if k == "stop_label_decision_gave_up" {
				found = true
			}
		}
		if found {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !found {
		t.Fatal("ten undecidable stops must raise one alert and stop re-queueing")
	}
	calls := func() int {
		mock.mu.Lock()
		defer mock.mu.Unlock()
		n := 0
		for _, id := range mock.getCalls {
			if id == "sb-cap" {
				n++
			}
		}
		return n
	}
	time.Sleep(600 * time.Millisecond)
	first := calls()
	time.Sleep(600 * time.Millisecond)
	if second := calls(); second != first {
		t.Fatalf("the requeue must stop after the alert, calls grew from %d to %d", first, second)
	}
	var gaveUps int
	for _, k := range alerts.snapshot() {
		if k == "stop_label_decision_gave_up" {
			gaveUps++
		}
	}
	if gaveUps != 1 {
		t.Fatalf("the cap must alert exactly once, got %d", gaveUps)
	}
}
