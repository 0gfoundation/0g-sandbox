package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestR7bShutdownWaitsForARunningPass(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	done := make(chan struct{})
	go func() {
		defer wg.Done()
		time.Sleep(1500 * time.Millisecond)
		close(done)
	}()
	start := time.Now()
	shutdownWaitPasses(&wg, 10*time.Second)
	if elapsed := time.Since(start); elapsed < 1400*time.Millisecond {
		t.Fatalf("shutdown returned after %v, before the running pass finished", elapsed)
	}
	select {
	case <-done:
	default:
		t.Fatal("shutdown returned while the pass was still running")
	}
}

func TestR7bShutdownGivesUpAtItsCap(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	defer wg.Done()
	start := time.Now()
	shutdownWaitPasses(&wg, 300*time.Millisecond)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown waited %v, past its cap", elapsed)
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("shutdown returned after %v, without waiting at all", elapsed)
	}
}

func TestR7bRunAccountPassRegistersItselfInTheWaitGroup(t *testing.T) {
	var wg sync.WaitGroup
	var inside atomic.Bool
	release := make(chan struct{})
	pass := func(context.Context) error {
		inside.Store(true)
		<-release
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runAccountPass(ctx, testLogger(), 2*time.Millisecond, "r7b", pass, &wg)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !inside.Load() {
		time.Sleep(2 * time.Millisecond)
	}
	if !inside.Load() {
		t.Fatal("the pass never ran")
	}
	if wgWaiters(&wg) != 1 {
		t.Fatalf("running passes = %d, want 1", wgWaiters(&wg))
	}
	close(release)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && wgWaiters(&wg) != 0 {
		time.Sleep(2 * time.Millisecond)
	}
	if wgWaiters(&wg) != 0 {
		t.Fatal("the pass never left the wait group")
	}
	cancel()
	wg.Wait()
}

func wgWaiters(wg *sync.WaitGroup) int {
	ch := make(chan struct{})
	go func() {
		wg.Wait()
		close(ch)
	}()
	select {
	case <-ch:
		return 0
	default:
		return 1
	}
}

func testLogger() *zap.Logger {
	return zap.NewNop()
}
