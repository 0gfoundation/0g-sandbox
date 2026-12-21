package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestR5PassLoopRecoversAPanicAndKeepsTicking(t *testing.T) {
	core, _ := observer.New(zap.WarnLevel)
	log := zap.New(core)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ticks atomic.Int32
	pass := func(context.Context) error {
		if ticks.Add(1) == 1 {
			panic("boom")
		}
		return nil
	}
	go runAccountPass(ctx, log, 2*time.Millisecond, "r5", pass)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ticks.Load() >= 2 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("the pass loop stopped after %d ticks: a panic was not recovered", ticks.Load())
}
