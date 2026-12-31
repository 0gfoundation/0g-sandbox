package main

import (
	"context"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestMockModeStartupRefusesMainnet(t *testing.T) {
	if err := mockModeStartupError(true, 16661); err == nil {
		t.Fatal("mock mode with CHAIN_ID 16661 did not refuse to start")
	}
	if err := mockModeStartupError(true, 16602); err != nil {
		t.Fatalf("mock mode on testnet refused to start: %v", err)
	}
	if err := mockModeStartupError(false, 16661); err != nil {
		t.Fatalf("real TEE on mainnet refused to start: %v", err)
	}
	if err := mockModeStartupError(false, 16602); err != nil {
		t.Fatalf("real TEE on testnet refused to start: %v", err)
	}
}

func TestMockModeWarnsEveryMinute(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	log := zap.New(core)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := startMockWarnLoop(ctx, log, true, 5*time.Millisecond)
	defer stop()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if logs.FilterMessage("mock TEE mode").Len() >= 2 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("mock mode warned %d times, want at least 2", logs.FilterMessage("mock TEE mode").Len())
}
