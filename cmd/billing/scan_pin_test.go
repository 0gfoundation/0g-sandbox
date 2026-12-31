package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

var testScanPin = "aa4f" + strings.Repeat("11", 30)

type countingAlerter struct {
	mu    sync.Mutex
	count int
	kinds []alert.Kind
}

func (a *countingAlerter) Notify(_ context.Context, kind alert.Kind, _ alert.Severity, _ string, _ map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.count++
	a.kinds = append(a.kinds, kind)
}

func (a *countingAlerter) snapshot() (int, []alert.Kind) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.count, append([]alert.Kind(nil), a.kinds...)
}

func scanIdentity(scanPin string, expires time.Time) *tee.AppIdentity {
	return &tee.AppIdentity{
		AppID: "broker", Signer: common.HexToAddress("0x1111111111111111111111111111111111111111"), RegisteredAt: 100,
		TLSPins: []string{"aabb"}, ExpiresAt: expires, ScanURL: "https://scan-" + scanPin, ScanPin: scanPin,
	}
}

func TestScanPin_RightScanResolves(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	chain := &instanceStub{epoch: 100, owner: common.HexToAddress("0x4444444444444444444444444444444444444444")}
	resolve := func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
		return scanIdentity(testScanPin, time.Now().Add(2*time.Minute)), nil
	}
	wrapped := scanCheckedResolve(testScanPin, resolve, zap.NewNop(), alert.Nop{}, time.Minute)
	identity := newAppIdentity("broker", 16602, "0x3333333333333333333333333333333333333333", "broker", "", rdb, chain, wrapped)
	if _, _, _, err := newAppAuthResolver(identity).Resolve(ctx, "broker"); err != nil {
		t.Fatalf("the pinned scan must resolve: %v", err)
	}
}

func TestScanPin_AnotherScanIsFailedLookup(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	chain := &instanceStub{epoch: 100, owner: common.HexToAddress("0x4444444444444444444444444444444444444444")}
	resolve := func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
		return scanIdentity("bb"+testScanPin[2:], time.Now().Add(2*time.Minute)), nil
	}
	core, logs := observedLogger()
	alerter := &countingAlerter{}
	wrapped := scanCheckedResolve(testScanPin, resolve, core, alerter, 50*time.Millisecond)
	identity := newAppIdentity("broker", 16602, "0x3333333333333333333333333333333333333333", "broker", "", rdb, chain, wrapped)
	clock := newMoveClock()
	identity.now = clock.Now
	resolver := newAppAuthResolver(identity)
	for i := 0; i < 3; i++ {
		if _, _, _, err := resolver.Resolve(ctx, "broker"); err == nil || !strings.Contains(err.Error(), "another scan") {
			t.Fatalf("wrong scan must be a failed lookup naming the scan: %v", err)
		}
	}
	if identity.cached != nil {
		t.Error("a wrong-scan identity must not be cached")
	}
	if v, err := rdb.Get(ctx, identity.key).Result(); err == nil {
		t.Errorf("the registration instance in Redis must stay untouched, found %q", v)
	}
	if n, kinds := alerter.snapshot(); n != 1 || len(kinds) != 1 || kinds[0] != "broker_scan" {
		t.Errorf("broker_scan alert must go out once, got %d %v", n, kinds)
	}
	if n := logs.Len(); n > 1 {
		t.Errorf("the mismatch log is rate limited, saw %d entries", n)
	}
	time.Sleep(60 * time.Millisecond)
	clock.Move(6 * time.Second)
	if _, _, _, err := resolver.Resolve(ctx, "broker"); err == nil {
		t.Fatal("wrong scan after the rate window must still be a failed lookup")
	}
	if n := logs.Len(); n != 2 {
		t.Errorf("after the rate window the mismatch is logged again, saw %d entries", n)
	}
	if n, _ := alerter.snapshot(); n != 1 {
		t.Errorf("the alert stays once across the rate window, saw %d", n)
	}
}

func TestScanPin_NoScanNameIsFailedLookup(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	chain := &instanceStub{epoch: 100, owner: common.HexToAddress("0x4444444444444444444444444444444444444444")}
	resolve := func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
		return scanIdentity("", time.Now().Add(2*time.Minute)), nil
	}
	wrapped := scanCheckedResolve(testScanPin, resolve, zap.NewNop(), alert.Nop{}, time.Minute)
	identity := newAppIdentity("broker", 16602, "0x3333333333333333333333333333333333333333", "broker", "", rdb, chain, wrapped)
	if _, _, _, err := newAppAuthResolver(identity).Resolve(ctx, "broker"); err == nil {
		t.Fatal("an identity no scan named must be a failed lookup")
	}
}

func TestScanPin_CachedRightIdentityCountsUntilLeaseEnds(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	chain := &instanceStub{epoch: 100, owner: common.HexToAddress("0x4444444444444444444444444444444444444444")}
	var lookups atomic.Int32
	resolve := func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
		if lookups.Add(1) == 1 {
			return scanIdentity(testScanPin, time.Now().Add(2*time.Minute)), nil
		}
		return scanIdentity("cc"+testScanPin[2:], time.Now().Add(2*time.Minute)), nil
	}
	wrapped := scanCheckedResolve(testScanPin, resolve, zap.NewNop(), alert.Nop{}, time.Minute)
	identity := newAppIdentity("broker", 16602, "0x3333333333333333333333333333333333333333", "broker", "", rdb, chain, wrapped)
	if _, _, _, err := newAppAuthResolver(identity).Resolve(ctx, "broker"); err != nil {
		t.Fatalf("first lookup with the right scan: %v", err)
	}
	if _, _, _, err := newAppAuthResolver(identity).Resolve(ctx, "broker"); err != nil {
		t.Fatalf("the cached right identity must keep serving: %v", err)
	}
	if lookups.Load() != 1 {
		t.Fatalf("the cached identity needs no lookup, saw %d", lookups.Load())
	}
	if _, err := identity.Current(ctx, 3*time.Minute); err == nil {
		t.Fatal("once the lease is too short, the wrong scan must fail the lookup")
	}
}

func TestScanPin_UnsetTakesAnyScan(t *testing.T) {
	ctx := context.Background()
	rdb := newTestRedis(t)
	chain := &instanceStub{epoch: 100, owner: common.HexToAddress("0x4444444444444444444444444444444444444444")}
	resolve := func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
		return scanIdentity("dd"+testScanPin[2:], time.Now().Add(2*time.Minute)), nil
	}
	core, logs := observedLogger()
	alerter := &countingAlerter{}
	wrapped := scanCheckedResolve("", resolve, core, alerter, time.Minute)
	identity := newAppIdentity("broker", 16602, "0x3333333333333333333333333333333333333333", "broker", "", rdb, chain, wrapped)
	if _, _, _, err := newAppAuthResolver(identity).Resolve(ctx, "broker"); err != nil {
		t.Fatalf("without the setting any scan resolves, as today: %v", err)
	}
	if n, _ := alerter.snapshot(); n != 0 {
		t.Errorf("no alert without the setting, saw %d", n)
	}
	if logs.Len() != 0 {
		t.Errorf("no mismatch log without the setting, saw %d", logs.Len())
	}
}

func TestScanPin_ResolveErrorPassesThrough(t *testing.T) {
	wrapped := scanCheckedResolve(testScanPin, func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
		return nil, errors.New("tapp down")
	}, zap.NewNop(), alert.Nop{}, time.Minute)
	if _, err := wrapped(context.Background(), 16602, "0x3333333333333333333333333333333333333333", "broker"); err == nil || !strings.Contains(err.Error(), "tapp down") {
		t.Fatalf("a lookup error must pass through unchanged: %v", err)
	}
}

func observedLogger() (*zap.Logger, *observer.ObservedLogs) {
	core, logs := observer.New(zap.ErrorLevel)
	return zap.New(core), logs
}
