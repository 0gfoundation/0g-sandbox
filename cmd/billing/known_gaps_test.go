package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"
)

func knownGapFixture(t *testing.T, signer common.Address) (*attestorIdentity, *instanceStub, *knownStubLookup, *moveClock) {
	t.Helper()
	identity, chain, lookup, clock := knownIdentityFixture(t, signer)
	identity.knownMaxAge = 24 * time.Hour
	identity.knownWaitLimit = 60 * time.Millisecond
	identity.knownRetryLimit = 10 * time.Millisecond
	return identity, chain, lookup, clock
}

func TestKnownAnswersTheSignerTheLookupBroughtWhileTheRegistryIsAway(t *testing.T) {
	oldKey, _ := crypto.GenerateKey()
	signerA := crypto.PubkeyToAddress(oldKey.PublicKey)
	signerB := common.HexToAddress("0x1212121212121212121212121212121212121212")
	identity, chain, lookup, clock := knownGapFixture(t, signerA)
	if _, err := identity.Current(context.Background(), 0); err != nil {
		t.Fatal(err)
	}

	chain.err = errors.New("rpc down")
	clock.Move(2 * time.Second)
	expireCachedLease(t)
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: signerB, RegisteredAt: 100,
		TLSPins: []string{"ccdd"}, ExpiresAt: time.Now().Add(5 * time.Second)})
	known, err := identity.Known(context.Background())
	if err != nil || known == nil || known.Signer != signerB {
		t.Fatalf("the answer the lookup brought must be served while the registry is away: %v, %v", known, err)
	}
	clock.Move(time.Minute)
	known, err = identity.Known(context.Background())
	if err != nil || known == nil || known.Signer != signerB {
		t.Fatalf("the signer the lookup brought must keep answering: %v, %v", known, err)
	}

	req := signedAppRequest(t, "broker", "provider-app", oldKey)
	mr := miniredis.RunT(t)
	nonces := &redisNonceStore{rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()})}
	_, _, rerr := appauth.Verify(req, "provider-app", func(string) bool { return true },
		identity.KnownAppAuthResolver(), nonces, time.Now())
	if rerr == nil || !errors.Is(rerr, appauth.ErrSignerMismatch) {
		t.Fatalf("a request signed by the old signer must be refused: %v", rerr)
	}
}

func TestKnownStaysFreshWhileOnlyTheRegistryIsAwayForADay(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, clock := knownGapFixture(t, signer)
	if _, err := identity.Current(context.Background(), 0); err != nil {
		t.Fatal(err)
	}

	chain.err = errors.New("rpc down")
	expireCachedLease(t)
	clock.Move(11 * time.Hour)
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: signer, RegisteredAt: 100,
		TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(5 * time.Second)})
	if known, err := identity.Known(context.Background()); err != nil || known == nil || known.Signer != signer {
		t.Fatalf("11h into an outage of the registry alone the lookup keeps it fresh: %v, %v", known, err)
	}
	clock.Move(14 * time.Hour)
	expireCachedLease(t)
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: signer, RegisteredAt: 100,
		TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(5 * time.Second)})
	if known, err := identity.Known(context.Background()); err != nil || known == nil || known.Signer != signer {
		t.Fatalf("25h into an outage of the registry the lookup answered all along and Known must answer: %v, %v", known, err)
	}
	if calls, _ := lookup.counts(); calls < 2 {
		t.Fatalf("the lookup must have refreshed the memory, got %d calls", calls)
	}
}

func TestKnownRefusesAnUnconfirmedRegistrationWhileTheRegistryIsAway(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, clock := knownGapFixture(t, signer)
	if _, err := identity.Current(context.Background(), 0); err != nil {
		t.Fatal(err)
	}

	chain.err = errors.New("rpc down")
	clock.Move(2 * time.Second)
	expireCachedLease(t)
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: signer, RegisteredAt: 200,
		TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(5 * time.Second)})
	if known, err := identity.Known(context.Background()); err == nil || known != nil {
		t.Fatalf("a registration this process never confirmed must be refused: %v, %v", known, err)
	}
	lookup.setErr(errors.New("tapp away"))
	expireCachedLease(t)
	if known, err := identity.Known(context.Background()); err == nil || known != nil {
		t.Fatalf("it must be refused from memory as well: %v, %v", known, err)
	}
}

func TestKnownRefusesALiveInstanceThatIsOnlyThePinnedOne(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, clock := knownGapFixture(t, signer)
	if _, err := identity.Current(context.Background(), 0); err != nil {
		t.Fatal(err)
	}

	identity.authorized = "200:" + strings.ToLower(chain.owner.Hex())
	chain.epoch = 200
	clock.Move(2 * time.Second)
	lookup.setErr(errors.New("tapp away"))
	expireCachedLease(t)
	if known, err := identity.Known(context.Background()); err == nil || known != nil || !errors.Is(err, tee.ErrNotVerified) {
		t.Fatalf("an instance that is the pinned one but not the remembered one must be refused: %v, %v", known, err)
	}
	chain.epoch, identity.authorized = 100, ""
	clock.Move(2 * time.Second)
	if known, err := identity.Known(context.Background()); err == nil || known != nil {
		t.Fatalf("the refused instance must be forgotten: %v, %v", known, err)
	}
}

func TestKnownHearsTheRegistryBesideTheHungLookup(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, clock := knownGapFixture(t, signer)
	if _, err := identity.Current(context.Background(), 0); err != nil {
		t.Fatal(err)
	}

	chain.epoch = 200
	clock.Move(2 * time.Second)
	hang := make(chan struct{})
	lookup.setBlock(hang)
	t.Cleanup(func() { close(hang) })
	expireCachedLease(t)
	start := time.Now()
	known, err := identity.Known(context.Background())
	elapsed := time.Since(start)
	if err == nil || known != nil || !errors.Is(err, tee.ErrNotVerified) {
		t.Fatalf("the registry's word beside a hung lookup must refuse: %v, %v", known, err)
	}
	if elapsed > identity.knownWaitLimit+300*time.Millisecond {
		t.Fatalf("the refusal must be heard within the wait limit, took %s", elapsed)
	}
}

func TestKnownWaitsForALongLookupWithoutARememberedIdentity(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, _, lookup, _ := knownGapFixture(t, signer)
	hang := make(chan struct{})
	go func() {
		time.Sleep(250 * time.Millisecond)
		close(hang)
	}()
	lookup.setBlock(hang)
	start := time.Now()
	known, err := identity.Known(context.Background())
	if err != nil || known == nil || known.Signer != signer {
		t.Fatalf("without a remembered identity Known waits for the lookup like Current: %v, %v", known, err)
	}
	if elapsed := time.Since(start); elapsed < 150*time.Millisecond {
		t.Fatalf("Known gave up after %s, before the lookup answered", elapsed)
	}
}

func TestWithdrawnIdentityDoesNotComeBackThroughAnOlderUse(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, clock := knownGapFixture(t, signer)
	if _, err := identity.Current(context.Background(), 0); err != nil {
		t.Fatal(err)
	}

	chain.block = make(chan struct{})
	clock.Move(2 * time.Second)
	useDone := make(chan error, 1)
	go func() {
		_, err := identity.Current(context.Background(), 0)
		useDone <- err
	}()
	for i := 0; chain.calls.Load() < 2; i++ {
		if i > 2000 {
			t.Fatal("the older use never reached the registry")
		}
		time.Sleep(time.Millisecond)
	}

	lookup.setErr(tee.NotVerified(errors.New("tee: ResolveAppIdentity: notfound")))
	if _, err := identity.Current(context.Background(), time.Hour); err == nil || !errors.Is(err, tee.ErrNotVerified) {
		t.Fatalf("the lookup's word about the app must fail the use: %v", err)
	}
	close(chain.block)
	if err := <-useDone; err == nil || !errors.Is(err, tee.ErrNotVerified) {
		t.Fatalf("a use that was still reading the registry must not bring back what was withdrawn: %v", err)
	}
	lookup.setErr(errors.New("tapp away"))
	if known, err := identity.Known(context.Background()); err == nil || known != nil {
		t.Fatalf("an outage after the withdrawal must find nothing remembered: %v, %v", known, err)
	}
}
