package main

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/settler"
	"go.uber.org/zap"
)

func TestASecondSignalOfAFinishedStopLeavesTheRestartedSandboxAlone(t *testing.T) {
	rdb, mock := newTestRedis(t), newMockDaytona(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))
	send := func(id string) {
		stopCh <- settler.StopSignal{SandboxID: id, Reason: "insufficient_balance", Token: "tok"}
	}
	for _, id := range []string{"sb-restarted", "sb-next"} {
		if err := rdb.Set(ctx, "stop:sandbox:"+id, "insufficient_balance|tok", 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	send("sb-restarted")
	waitKeyGone(t, rdb, "stop:sandbox:sb-restarted", 3*time.Second)
	mock.mu.Lock()
	delete(mock.archived, "sb-restarted")
	mock.mu.Unlock()

	send("sb-restarted")
	send("sb-next")
	waitKeyGone(t, rdb, "stop:sandbox:sb-next", 3*time.Second)
	stops := 0
	for _, id := range mock.stoppedIDs() {
		if id == "sb-restarted" {
			stops++
		}
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if stops != 1 || mock.archived["sb-restarted"] {
		t.Fatalf("one stop order stopped the sandbox %d times, archived again: %v", stops, mock.archived["sb-restarted"])
	}
}

func TestASignalWhoseMarkerBelongsToANewerStopIsDropped(t *testing.T) {
	rdb, mock := newTestRedis(t), newMockDaytona(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopCh := make(chan settler.StopSignal, 4)
	go runStopHandler(ctx, stopCh, mock.client(), rdb, &noopAlerter{}, zap.NewNop(), nil, productionStopHooks(true))
	for id, token := range map[string]string{"sb-race": "token-new", "sb-next": "tok"} {
		if err := rdb.Set(ctx, "stop:sandbox:"+id, "insufficient_balance|"+token, 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	old := settler.StopSignal{SandboxID: "sb-race", Reason: "insufficient_balance", Token: "token-old"}
	stopCh <- old
	stopCh <- settler.StopSignal{SandboxID: "sb-next", Reason: "insufficient_balance", Token: "tok"}
	waitKeyGone(t, rdb, "stop:sandbox:sb-next", 3*time.Second)
	if n, err := stopMarkerDelIfOwned.Run(ctx, rdb, []string{"stop:sandbox:sb-race"}, ownedMarkerValues(old)...).Int(); err != nil || n != 0 {
		t.Fatalf("an older signal removed the newer stop's marker: %d %v", n, err)
	}
	if v, err := rdb.Get(ctx, "stop:sandbox:sb-race").Result(); err != nil || v != "insufficient_balance|token-new" {
		t.Fatalf("the newer stop's marker is %q, %v", v, err)
	}
	for _, id := range mock.stoppedIDs() {
		if id == "sb-race" {
			t.Fatal("the older signal carried the stop out")
		}
	}
}
