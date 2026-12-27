package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
)

func TestKnownRefusesAnAppThatTheRegistryNoLongerHas(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, clock := knownGapFixture(t, signer)
	if _, err := identity.Current(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	owner := chain.owner
	chain.epoch, chain.owner = 0, common.Address{}
	lookup.setErr(errors.New("tapp away"))
	clock.Move(2 * time.Second)
	expireCachedLease(t)
	if known, err := identity.Known(context.Background()); known != nil || !errors.Is(err, tee.ErrNotVerified) {
		t.Fatalf("an app that the registry no longer has must be refused: %v, %v", known, err)
	}
	chain.epoch, chain.owner = 100, owner
	clock.Move(2 * time.Second)
	if known, err := identity.Known(context.Background()); known != nil || err == nil {
		t.Fatalf("it must be forgotten: %v, %v", known, err)
	}
}

func TestARegistryThatCannotBeReadTakesNothingAway(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, clock := knownGapFixture(t, signer)
	chain.err = errors.New("rpc down")
	for range 3 {
		known, err := identity.Known(context.Background())
		if known != nil || err == nil {
			t.Fatalf("a registration that nobody has confirmed must not be served: %v, %v", known, err)
		}
		if errors.Is(err, tee.ErrNotVerified) {
			t.Fatalf("a registry that cannot be read is no word about the app: %v", err)
		}
	}
	if calls, _ := lookup.counts(); calls != 1 {
		t.Fatalf("%d lookups while only the registry was away, want the one whose answer is still good", calls)
	}
	chain.err = nil
	clock.Move(time.Second)
	if known, err := identity.Known(context.Background()); err != nil || known.Signer != signer {
		t.Fatalf("with the registry back: %v, %v", known, err)
	}
	if calls, _ := lookup.counts(); calls != 1 {
		t.Fatalf("%d lookups, want 1", calls)
	}
}

func TestALookupUnderWayBringsBackNothingThatTheRegistryRefused(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, clock := knownGapFixture(t, signer)
	if _, err := identity.Current(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	lookup.setBlock(hang)
	expireCachedLease(t)
	owner := chain.owner
	chain.epoch, chain.owner = 0, common.Address{}
	clock.Move(2 * time.Second)
	if known, err := identity.Known(context.Background()); known != nil || !errors.Is(err, tee.ErrNotVerified) {
		t.Fatalf("an app that the registry no longer has must be refused: %v, %v", known, err)
	}
	_, rets := lookup.counts()
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: signer, RegisteredAt: 100,
		TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(time.Second)})
	close(hang)
	waitForReturns(t, lookup, rets+1)
	chain.err = errors.New("rpc down")
	lookup.setErr(errors.New("tapp away"))
	clock.Move(2 * time.Second)
	expireCachedLease(t)
	if known, err := identity.Known(context.Background()); known != nil || err == nil {
		t.Fatalf("what the registry refused came back with a lookup that was under way: %v, %v", known, err)
	}
	chain.err, chain.epoch, chain.owner = nil, 100, owner
	clock.Move(2 * time.Second)
	if known, err := identity.Known(context.Background()); err != nil || known.Signer != signer {
		t.Fatalf("the registry names it again, and the lookup is less than a day old: %v, %v", known, err)
	}
}

func TestTheRegistrysRefusalCostsNoNewLookup(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, clock := knownGapFixture(t, signer)
	if _, err := identity.Current(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	chain.epoch = 200
	clock.Move(2 * time.Second)
	for range 5 {
		if _, err := identity.Current(context.Background(), 0); !errors.Is(err, tee.ErrNotVerified) {
			t.Fatalf("another registration must be refused: %v", err)
		}
	}
	if calls, _ := lookup.counts(); calls != 1 {
		t.Fatalf("%d lookups for five refusals while the lookup's answer was good, want 1", calls)
	}
}

func TestAUseReadsTheRegistryOnceWhileTheIdentityIsCurrent(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, _, clock := knownGapFixture(t, signer)
	if _, err := identity.Known(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := chain.calls.Load()
	for range 5 {
		if _, err := identity.Known(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if n := chain.calls.Load() - before; n != 0 {
		t.Fatalf("five uses in one second read the registry %d times, want the one answer they share", n)
	}
	for range 5 {
		clock.Move(2 * time.Second)
		if _, err := identity.Known(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := chain.calls.Load() - before; n != 5 {
		t.Fatalf("a use in each of five later seconds read the registry %d times, want 5", n)
	}
}

func TestTheReasonOfAFailedLookupIsToldInThePauseAfterIt(t *testing.T) {
	identity, lookup, clock, _, recorder := knownNotifyFixture(t, time.Second)
	identity.knownRetryLimit = time.Hour
	if _, err := identity.Known(context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup.setErr(errors.New("tapp away"))
	expireCachedLease(t)
	for range 2 {
		if _, err := identity.Known(context.Background()); err != nil {
			t.Fatal(err)
		}
		clock.Move(59 * time.Minute)
	}
	identity.knownRetryLimit = 24 * time.Hour
	if _, err := identity.Known(context.Background()); err != nil {
		t.Fatal(err)
	}
	events := recorder.snapshot()
	if len(events) != 1 {
		t.Fatalf("%d alerts, want 1", len(events))
	}
	if last, _ := events[0].Details["last_error"].(string); !strings.Contains(last, "tapp away") {
		t.Fatalf("the alert tells %q instead of why the lookup failed", last)
	}
}

type contextAlerts struct{ errs []error }

func (a *contextAlerts) Notify(ctx context.Context, _ alert.Kind, _ alert.Severity, _ string, _ map[string]any) {
	a.errs = append(a.errs, ctx.Err())
}

func TestTheAlertCanBeWrittenDownWhenTheLookupUsedUpTheTime(t *testing.T) {
	identity, lookup, clock, _, _ := knownNotifyFixture(t, time.Second)
	alerts := &contextAlerts{}
	identity.alerter = alerts
	if _, err := identity.Known(context.Background()); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	lookup.setBlock(hang)
	t.Cleanup(func() { close(hang) })
	expireCachedLease(t)
	for range 2 {
		if _, err := identity.Known(context.Background()); err != nil {
			t.Fatal(err)
		}
		clock.Move(61 * time.Minute)
	}
	if len(alerts.errs) != 1 || alerts.errs[0] != nil {
		t.Fatalf("the alert was raised with %v, want once and with time left", alerts.errs)
	}
}
