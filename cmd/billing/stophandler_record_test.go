package main

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

func seedOpenLedgerRecord(t *testing.T, rdb *redis.Client, sandboxID, accountID string) {
	t.Helper()
	if err := acctusage.NewLedger(rdb).Create(context.Background(), acctusage.Record{
		SandboxID: sandboxID, OrderID: "o-" + sandboxID, AccountID: accountID,
		Rate: "1000:2000:3000", CPU: 1, MemGB: 1, DiskGB: 1,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRunStopHandler_AnUnlabelledSandboxWithAnOpenRecordStopsNeverArchives(t *testing.T) {
	for _, reason := range []string{"unknown_order", "spec_mismatch", "broker_unreachable", "order_closed"} {
		t.Run(reason, func(t *testing.T) {
			mock := newMockDaytona(t)
			rdb := newTestRedis(t)
			seedOpenLedgerRecord(t, rdb, "sb-unlabelled", "acc-1")
			if err := rdb.Set(context.Background(), "stop:sandbox:sb-unlabelled", reason+"|tok", 0).Err(); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stopCh := make(chan settler.StopSignal, 4)
			go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))
			stopCh <- settler.StopSignal{SandboxID: "sb-unlabelled", Reason: reason, Token: "tok"}
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				mock.mu.Lock()
				_, archived := mock.archived["sb-unlabelled"]
				stopped := false
				for _, id := range mock.stopped {
					if id == "sb-unlabelled" {
						stopped = true
					}
				}
				mock.mu.Unlock()
				if archived {
					t.Fatal("an account stop of an unlabelled sandbox must never archive it")
				}
				if stopped {
					if n, _ := rdb.Exists(context.Background(), "stop:sandbox:sb-unlabelled").Result(); n == 0 {
						return
					}
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("the stop of an unlabelled sandbox with an open record never finished")
		})
	}
}

func TestRunStopHandler_AnAccountMarkerSurvivesARestartBetweenStopAndArchive(t *testing.T) {
	mock := newMockDaytona(t)
	rdb := newTestRedis(t)
	seedOpenLedgerRecord(t, rdb, "sb-unlabelled", "acc-1")
	if err := rdb.Set(context.Background(), "stop:sandbox:sb-unlabelled", "order_closed|tok|account", 0).Err(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))
	go runPendingStopRecovery(ctx, rdb, stopCh, zap.NewNop())

	waitKeyGone(t, rdb, "stop:sandbox:sb-unlabelled", 5*time.Second)
	mock.mu.Lock()
	_, archived := mock.archived["sb-unlabelled"]
	mock.mu.Unlock()
	if archived {
		t.Fatal("an account stop recovered from its marker must never archive the sandbox")
	}
}

func TestRunStopHandler_AWalletSandboxWithoutARecordIsArchivedAsBefore(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	bg := context.Background()
	if err := rdb.Set(bg, "stop:sandbox:sb-chain", "insufficient_balance|tok", 0).Err(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))
	stopCh <- settler.StopSignal{SandboxID: "sb-chain", Reason: "insufficient_balance", Token: "tok"}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if n, _ := rdb.Exists(bg, "stop:sandbox:sb-chain").Result(); n == 0 {
			mock.mu.Lock()
			mockArchived := mock.archived["sb-chain"]
			mockStopped := false
			for _, id := range mock.stopped {
				if id == "sb-chain" {
					mockStopped = true
				}
			}
			mock.mu.Unlock()
			if !mockArchived || !mockStopped {
				t.Fatalf("a wallet sandbox without a record is stopped and archived as before, got archived=%v stopped=%v", mockArchived, mockStopped)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the wallet sandbox's stop never finished")
}
