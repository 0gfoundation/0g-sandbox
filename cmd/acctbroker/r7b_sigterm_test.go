package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

func TestR7bShutdownWaitsForARunningPass(t *testing.T) {
	var tr passTracker
	if !tr.begin() {
		t.Fatal("a fresh tracker refused its first pass")
	}
	done := make(chan struct{})
	go func() {
		defer tr.end()
		time.Sleep(1200 * time.Millisecond)
		close(done)
	}()
	start := time.Now()
	tr.close(10 * time.Second)
	elapsed := time.Since(start)
	select {
	case <-done:
	default:
		t.Fatal("shutdown returned while the pass was still running")
	}
	if elapsed < 1100*time.Millisecond {
		t.Fatalf("shutdown returned after %v, before the running pass finished", elapsed)
	}
}

func TestR7bShutdownGivesUpAtItsCap(t *testing.T) {
	var tr passTracker
	if !tr.begin() {
		t.Fatal("a fresh tracker refused its first pass")
	}
	defer tr.end()
	start := time.Now()
	tr.close(300 * time.Millisecond)
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("shutdown waited %v, past its cap", elapsed)
	}
	if elapsed < 250*time.Millisecond {
		t.Fatalf("shutdown returned after %v, without waiting at all", elapsed)
	}
}

func TestR7bRunAccountPassRegistersItselfInTheWaitGroup(t *testing.T) {
	var tr passTracker
	var inside atomic.Bool
	release := make(chan struct{})
	pass := func(context.Context) error {
		inside.Store(true)
		<-release
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runAccountPass(ctx, zap.NewNop(), 2*time.Millisecond, "r7b", pass, &tr)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !inside.Load() {
		time.Sleep(2 * time.Millisecond)
	}
	if !inside.Load() {
		t.Fatal("the pass never ran")
	}
	trClosed := make(chan struct{})
	go func() {
		tr.close(10 * time.Second)
		close(trClosed)
	}()
	select {
	case <-trClosed:
		t.Fatal("shutdown did not wait for the running pass")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	cancel()
	select {
	case <-trClosed:
	case <-time.After(30 * time.Second):
		t.Fatal("shutdown never returned after the pass ended")
	}
	if tr.begin() {
		t.Fatal("a closed tracker admitted a pass")
	}
}

func TestR7bATrackerAdmitsItsPassesUntilClosed(t *testing.T) {
	var tr passTracker
	if !tr.begin() || !tr.begin() {
		t.Fatal("the tracker admitted too few passes")
	}
	tr.close(0)
	if tr.begin() {
		t.Fatal("a closed tracker admitted a pass")
	}
}
