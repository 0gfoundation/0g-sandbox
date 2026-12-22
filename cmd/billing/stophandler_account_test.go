package main

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"github.com/0gfoundation/0g-sandbox/internal/usage"
	"go.uber.org/zap"
)

func TestProductionStopHooksShape(t *testing.T) {
	hooks := productionStopHooks(true)
	if !hooks.keep[usage.ReasonDiskOverSize] {
		t.Fatal("the production hooks must keep disk-over-size stops stop-only")
	}
	if !hooks.accountRoute {
		t.Fatal("the production hooks must enable the account route")
	}
	if productionStopHooks(false).accountRoute {
		t.Fatal("the production hooks must reflect the account route flag")
	}
}

func TestRunStopHandler_AccountSandboxStopOnlyEveryReason(t *testing.T) {
	for _, reason := range []string{"unknown_order", "spec_mismatch", "broker_unreachable", "order_closed"} {
		t.Run(reason, func(t *testing.T) {
			rdb := newTestRedis(t)
			mock := newMockDaytona(t)
			mock.acctIDs["sb-acct"] = true
			bg := context.Background()
			if err := rdb.Set(bg, "stop:sandbox:sb-acct", reason, 0).Err(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			stopCh := make(chan settler.StopSignal, 4)
			go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))
			stopCh <- settler.StopSignal{SandboxID: "sb-acct", Reason: reason}
			waitKeyGone(t, rdb, "stop:sandbox:sb-acct", 3*time.Second)
			mock.mu.Lock()
			_, archived := mock.archived["sb-acct"]
			mock.mu.Unlock()
			if archived {
				t.Fatal("an account-route stop archived the sandbox")
			}
		})
	}
}

func TestRunStopHandler_ChainReasonArchives(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	bg := context.Background()
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))
	stopCh <- settler.StopSignal{SandboxID: "sb-chain", Reason: "insufficient_balance"}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		_, archived := mock.archived["sb-chain"]
		mock.mu.Unlock()
		if archived {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("a chain sandbox with an insufficient-balance stop must be archived")
}

func waitForHandlerSettle(t *testing.T, mock *mockDaytona, id string) {
	t.Helper()
	var last int
	stable := 0
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		mock.mu.Lock()
		calls := 0
		for _, got := range mock.getCalls {
			if got == id {
				calls++
			}
		}
		mock.mu.Unlock()
		if calls == last {
			stable++
		} else {
			stable = 0
			last = calls
		}
		if calls > 0 && stable >= 4 {
			return
		}
	}
}

func TestRunStopHandler_AccountDecisionRetriedOnLookupError(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.acctIDs["sb-acct"] = true
	mock.errNTimes["sb-acct"] = 3
	bg := context.Background()
	if err := rdb.Set(bg, "stop:sandbox:sb-acct", "unknown_order", 0).Err(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))

	stopCh <- settler.StopSignal{SandboxID: "sb-acct", Reason: "unknown_order"}
	waitKeyGone(t, rdb, "stop:sandbox:sb-acct", 3*time.Second)
	mock.mu.Lock()
	_, archived := mock.archived["sb-acct"]
	mock.mu.Unlock()
	if archived {
		t.Fatal("an account sandbox must stay unarchived after a retried lookup")
	}
}

func TestRunStopHandler_LookupRecoversSameRunArchivesChain(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.errNTimes["sb-chain"] = 3
	bg := context.Background()
	if err := rdb.Set(bg, "stop:sandbox:sb-chain", "insufficient_balance", 0).Err(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))

	stopCh <- settler.StopSignal{SandboxID: "sb-chain", Reason: "insufficient_balance"}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		_, archived := mock.archived["sb-chain"]
		mock.mu.Unlock()
		if archived {
			if n, _ := rdb.Exists(bg, "stop:sandbox:sb-chain").Result(); n == 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("a chain sandbox whose lookup recovers must be archived and its marker cleared in the same handler run")
}

func TestRunStopHandler_PersistentLookupErrorKeepsMarkerAndNeverArchives(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.acctIDs["sb-acct"] = true
	mock.errIDs["sb-acct"] = true
	bg := context.Background()
	if err := rdb.Set(bg, "stop:sandbox:sb-acct", "unknown_order", 0).Err(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))

	stopCh <- settler.StopSignal{SandboxID: "sb-acct", Reason: "unknown_order"}
	waitForHandlerSettle(t, mock, "sb-acct")
	mock.mu.Lock()
	_, archived := mock.archived["sb-acct"]
	mock.mu.Unlock()
	if archived {
		t.Fatal("an undecidable sandbox must never be archived")
	}
	if n, _ := rdb.Exists(bg, "stop:sandbox:sb-acct").Result(); n != 1 {
		t.Fatal("an undecidable sandbox must keep its marker")
	}
}

func TestRunStopHandler_NoBrokerAppIDArchivesAccountLabelledSandbox(t *testing.T) {
	rdb := newTestRedis(t)
	mock := newMockDaytona(t)
	mock.acctIDs["sb-acct"] = true
	bg := context.Background()
	if err := rdb.Set(bg, "stop:sandbox:sb-acct", "insufficient_balance", 0).Err(); err != nil {
		t.Fatal(err)
	}
	hooks := stopHooks{keep: map[string]bool{usage.ReasonDiskOverSize: true}, accountRoute: false}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, hooks)

	stopCh <- settler.StopSignal{SandboxID: "sb-acct", Reason: "insufficient_balance"}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		_, archived := mock.archived["sb-acct"]
		mock.mu.Unlock()
		if archived {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("with BROKER_APP_ID unset the label lookup is skipped and every sandbox archives like a chain one")
}
