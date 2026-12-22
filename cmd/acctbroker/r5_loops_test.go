package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type r5CmdAlerter struct {
	mu     sync.Mutex
	alerts []string
}

func (a *r5CmdAlerter) Notify(ctx context.Context, kind alert.Kind, sev alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, string(kind))
}

func (a *r5CmdAlerter) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.alerts)
}

func TestR5PassLoopRecoversAPanicAndKeepsTicking(t *testing.T) {
	core, _ := observer.New(zap.WarnLevel)
	log := zap.New(core)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := &r5CmdAlerter{}
	prev := loopAlerter
	loopAlerter = rec
	defer func() { loopAlerter = prev }()
	var ticks atomic.Int32
	pass := func(context.Context) error {
		if ticks.Add(1) == 1 {
			panic("boom")
		}
		return nil
	}
	go runAccountPass(ctx, log, 2*time.Millisecond, "r5", pass, &sync.WaitGroup{})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ticks.Load() >= 2 {
			if rec.count() != 1 {
				t.Fatalf("the recovered panic raised %d alerts, want 1", rec.count())
			}
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("the pass loop stopped after %d ticks: a panic was not recovered", ticks.Load())
}
