package main

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/alicebob/miniredis/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"
)

type moveClock struct {
	mu sync.Mutex
	t  time.Time
}

func newMoveClock() *moveClock {
	return &moveClock{t: time.Now()}
}

func (c *moveClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *moveClock) Move(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type knownStubLookup struct {
	mu    sync.Mutex
	ident *tee.AppIdentity
	err   error
	block chan struct{}
	calls int
	rets  int
}

func (s *knownStubLookup) setIdentity(ident *tee.AppIdentity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ident = ident
	s.err = nil
}

func (s *knownStubLookup) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
	s.ident = nil
}

func (s *knownStubLookup) setBlock(block chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.block = block
}

func (s *knownStubLookup) counts() (calls, rets int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls, s.rets
}

func (s *knownStubLookup) resolve(ctx context.Context, _ uint64, _, _ string) (*tee.AppIdentity, error) {
	s.mu.Lock()
	s.calls++
	ident, err, block := s.ident, s.err, s.block
	s.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			s.mu.Lock()
			s.rets++
			s.mu.Unlock()
			return nil, ctx.Err()
		}
	}
	s.mu.Lock()
	ident, err = s.ident, s.err
	s.rets++
	s.mu.Unlock()
	return ident, err
}

func waitForReturns(t *testing.T, lookup *knownStubLookup, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, rets := lookup.counts(); rets >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	_, rets := lookup.counts()
	t.Fatalf("lookup did not finish: %d returns, want %d", rets, want)
}

func knownIdentityFixture(t *testing.T, signer common.Address) (*attestorIdentity, *instanceStub, *knownStubLookup, *moveClock) {
	t.Helper()
	chain := &instanceStub{epoch: 100, owner: common.HexToAddress("0x4444444444444444444444444444444444")}
	lookup := &knownStubLookup{}
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: signer, RegisteredAt: 100,
		TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(time.Second)})
	mr := miniredis.RunT(t)
	identity := newAppIdentity("broker", 16602, "0x3333333333333333333333333333333333333333", "broker", "",
		redis.NewClient(&redis.Options{Addr: mr.Addr()}), chain, lookup.resolve)
	clock := newMoveClock()
	identitySetClock(t, identity, clock.Now)
	if err := identity.storeAuthorized(context.Background()); err != nil {
		t.Fatal(err)
	}
	return identity, chain, lookup, clock
}

func identitySetClock(t *testing.T, a *attestorIdentity, now func() time.Time) {
	t.Helper()
	field := reflectField(t, a, "now")
	reflectNewAt(t, field).Set(reflect.ValueOf(now))
}

func identitySetDuration(t *testing.T, a *attestorIdentity, name string, d time.Duration) {
	t.Helper()
	field := reflectField(t, a, name)
	reflectNewAt(t, field).Set(reflect.ValueOf(d))
}

func reflectField(t *testing.T, a *attestorIdentity, name string) reflect.Value {
	t.Helper()
	field := reflect.ValueOf(a).Elem().FieldByName(name)
	if !field.IsValid() {
		t.Fatalf("attestorIdentity has no field %q: this item's fix is not in", name)
	}
	return field
}

func reflectNewAt(t *testing.T, field reflect.Value) reflect.Value {
	t.Helper()
	return reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()
}

func callKnown(t *testing.T, a *attestorIdentity, ctx context.Context) (*tee.AppIdentity, error) {
	t.Helper()
	known, ok := any(a).(interface {
		Known(context.Context) (*tee.AppIdentity, error)
	})
	if !ok {
		t.Fatal("attestorIdentity has no Known method: this item's fix is not in")
	}
	return known.Known(ctx)
}

func callKnownResolver(t *testing.T, a *attestorIdentity) appauth.Resolver {
	t.Helper()
	resolver, ok := any(a).(interface {
		KnownAppAuthResolver() appauth.Resolver
	})
	if !ok {
		t.Fatal("attestorIdentity has no KnownAppAuthResolver: this item's fix is not in")
	}
	return resolver.KnownAppAuthResolver()
}

func expireCachedLease(t *testing.T) {
	t.Helper()
	time.Sleep(1100 * time.Millisecond)
}

func TestKnownAnswersWithTheCurrentIdentityWhileTheLookupAnswers(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, _, _, _ := knownIdentityFixture(t, signer)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	current, err := identity.Current(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	known, err := callKnown(t, identity, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if known.Signer != current.Signer || len(known.TLSPins) != len(current.TLSPins) {
		t.Fatalf("known %v does not match current %v", known, current)
	}
}

func TestKnownServesTheRememberedIdentityNearlyADayIntoAnOutage(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, _, lookup, clock := knownIdentityFixture(t, signer)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	identitySetDuration(t, identity, "knownWaitLimit", 40*time.Millisecond)
	identitySetDuration(t, identity, "knownRetryLimit", 10*time.Millisecond)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup.setErr(errors.New("tapp away"))
	expireCachedLease(t)
	clock.Move(23*time.Hour + 57*time.Minute)
	for i := 0; i < 10; i++ {
		known, err := callKnown(t, identity, context.Background())
		if err != nil || known.Signer != signer {
			t.Fatalf("23h57m into the outage: %v, %v", known, err)
		}
	}
	clock.Move(2 * time.Minute)
	known, err := callKnown(t, identity, context.Background())
	if err != nil || known.Signer != signer {
		t.Fatalf("23h59m into the outage: %v, %v", known, err)
	}
	clock.Move(2 * time.Minute)
	if known, err := callKnown(t, identity, context.Background()); err == nil || known != nil {
		t.Fatalf("24h1m into the outage must fail: %v, %v", known, err)
	}
}

func TestKnownHungLookupCostsAtMostTheBudgetAndItsAnswerCounts(t *testing.T) {
	signerA := common.HexToAddress("0x1111111111111111111111111111111111111111")
	signerB := common.HexToAddress("0x1212121212121212121212121212121212121212")
	identity, _, lookup, _ := knownIdentityFixture(t, signerA)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	identitySetDuration(t, identity, "knownWaitLimit", 40*time.Millisecond)
	identitySetDuration(t, identity, "knownRetryLimit", 10*time.Millisecond)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	lookup.setBlock(hang)
	expireCachedLease(t)
	start := time.Now()
	known, err := callKnown(t, identity, context.Background())
	elapsed := time.Since(start)
	if err != nil || known == nil || known.Signer != signerA {
		t.Fatalf("a hung lookup must answer from memory: %v, %v", known, err)
	}
	if elapsed > 240*time.Millisecond {
		t.Fatalf("a hung lookup cost %s, want at most the shortened budget", elapsed)
	}
	_, rets := lookup.counts()
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: signerB, RegisteredAt: 100,
		TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(time.Second)})
	close(hang)
	waitForReturns(t, lookup, rets+1)
	for i := 0; i < 100; i++ {
		known, err := callKnown(t, identity, context.Background())
		if err == nil && known != nil && known.Signer == signerB {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the answer the hung lookup brought did not count")
}

func TestKnownNotFoundEndsAtOnceAndAnOutageRightAfterFindsNothing(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, _, lookup, clock := knownIdentityFixture(t, signer)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	identitySetDuration(t, identity, "knownWaitLimit", 40*time.Millisecond)
	identitySetDuration(t, identity, "knownRetryLimit", 10*time.Millisecond)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup.setErr(tee.NotVerified(errors.New("tee: ResolveAppIdentity: notfound")))
	expireCachedLease(t)
	start := time.Now()
	known, err := callKnown(t, identity, context.Background())
	if err == nil || known != nil {
		t.Fatal("NotFound must end the request with an error")
	}
	if !errors.Is(err, tee.ErrNotVerified) {
		t.Fatalf("NotFound must be a word about the app: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("NotFound ended after %s, want at once", elapsed)
	}
	lookup.setErr(errors.New("tapp away"))
	clock.Move(time.Minute)
	if known, err := callKnown(t, identity, context.Background()); err == nil || known != nil {
		t.Fatalf("an outage right after NotFound must find nothing remembered: %v, %v", known, err)
	}
}

func TestKnownRefusesAndForgetsWhenTheRegistryNamesAnotherInstance(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, _ := knownIdentityFixture(t, signer)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	identitySetDuration(t, identity, "knownWaitLimit", 40*time.Millisecond)
	identitySetDuration(t, identity, "knownRetryLimit", 10*time.Millisecond)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup.setErr(errors.New("tapp away"))
	chain.epoch = 200
	expireCachedLease(t)
	if known, err := callKnown(t, identity, context.Background()); err == nil || known != nil || !errors.Is(err, tee.ErrNotVerified) {
		t.Fatalf("another registration instance must be refused: %v, %v", known, err)
	}
	chain.epoch = 100
	if known, err := callKnown(t, identity, context.Background()); err == nil || known != nil {
		t.Fatalf("the refused instance must be forgotten: %v, %v", known, err)
	}
}

func TestKnownServesWhenTheRegistryIsAwayWhileCurrentFails(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, chain, lookup, _ := knownIdentityFixture(t, signer)
	identitySetDuration(t, identity, "knownMaxAge", 2*time.Hour)
	identitySetDuration(t, identity, "knownWaitLimit", 40*time.Millisecond)
	identitySetDuration(t, identity, "knownRetryLimit", 10*time.Millisecond)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup.setErr(errors.New("tapp away"))
	chain.err = errors.New("rpc down")
	expireCachedLease(t)
	if _, err := identity.Current(context.Background(), 0); err == nil {
		t.Fatal("Current must fail while the registry is away")
	}
	for i := 0; i < 10; i++ {
		known, err := callKnown(t, identity, context.Background())
		if err != nil || known == nil || known.Signer != signer {
			t.Fatalf("an unreadable registry is no word about the app, so the known identity serves: %v, %v", known, err)
		}
	}
}

func TestKnownRefusesTheOldSignerWhenAnotherTookItsPlace(t *testing.T) {
	oldKey, _ := crypto.GenerateKey()
	signerA := crypto.PubkeyToAddress(oldKey.PublicKey)
	signerB := common.HexToAddress("0x1212121212121212121212121212121212121212")
	identity, _, lookup, _ := knownIdentityFixture(t, signerA)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	expireCachedLease(t)
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: signerB, RegisteredAt: 100,
		TLSPins: []string{"ccdd"}, ExpiresAt: time.Now().Add(time.Second)})
	var known *tee.AppIdentity
	err := error(nil)
	for i := 0; i < 100; i++ {
		known, err = callKnown(t, identity, context.Background())
		if err == nil && known != nil && known.Signer == signerB {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || known == nil || known.Signer != signerB {
		t.Fatalf("the new signer must take the old one's place at once: %v, %v", known, err)
	}
	lookup.setErr(errors.New("tapp away"))
	expireCachedLease(t)
	known, err = callKnown(t, identity, context.Background())
	if err != nil || known == nil || known.Signer != signerB || !samePins(known.TLSPins, []string{"ccdd"}) {
		t.Fatalf("the remembered identity must be the new one: %v, %v", known, err)
	}

	req := signedAppRequest(t, "broker", "provider-app", oldKey)
	mr := miniredis.RunT(t)
	nonces := &redisNonceStore{rdb: redis.NewClient(&redis.Options{Addr: mr.Addr()})}
	_, _, err = appauth.Verify(req, "provider-app", func(string) bool { return true }, callKnownResolver(t, identity), nonces, time.Now())
	if err == nil || !errors.Is(err, appauth.ErrSignerMismatch) {
		t.Fatalf("a request signed by the old signer must be refused: %v", err)
	}
}

type redisNonceStore struct{ rdb *redis.Client }

func (s *redisNonceStore) Use(ctx context.Context, nonce string, until time.Time) (bool, error) {
	return s.rdb.SetNX(ctx, "auth:appnonce:"+nonce, 1, time.Until(until)).Result()
}

func signedAppRequest(t *testing.T, appID, audience string, key *ecdsa.PrivateKey) *http.Request {
	t.Helper()
	hdr, err := appauth.Sign(key, appID, audience, http.MethodPost, "/v1/x", nil, []byte("{}"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/x", nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return req
}

func samePins(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestKnownSharesOneLookupAndSpacesTheNext(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, _, lookup, clock := knownIdentityFixture(t, signer)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	identitySetDuration(t, identity, "knownWaitLimit", 200*time.Millisecond)
	hang := make(chan struct{})
	lookup.setBlock(hang)
	var wg sync.WaitGroup
	errs := make(chan error, 100)
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := callKnown(t, identity, context.Background())
			errs <- err
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		calls, _ := lookup.counts()
		if calls >= 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(hang)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls, _ := lookup.counts(); calls != 1 {
		t.Fatalf("%d lookups for a hundred at once, want 1", calls)
	}
	lookup.setErr(errors.New("tapp away"))
	expireCachedLease(t)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	calls, _ := lookup.counts()
	clock.Move(2 * time.Second)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if newCalls, _ := lookup.counts(); newCalls != calls {
		t.Fatalf("Known began %d lookups inside the cooldown, want 0", newCalls-calls)
	}
	if _, err := identity.Current(context.Background(), 0); err == nil {
		t.Fatal("the lookup is still failing")
	}
	if newCalls, _ := lookup.counts(); newCalls != calls+1 {
		t.Fatalf("Current began %d lookups inside the cooldown, want 1", newCalls-calls)
	}
	clock.Move(10 * time.Second)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if newCalls, _ := lookup.counts(); newCalls != calls+2 {
		t.Fatalf("Known began %d lookups after the cooldown, want 1", newCalls-calls-1)
	}
}

func TestKnownMaxAgeZeroBehavesAsCurrent(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, _, lookup, _ := knownIdentityFixture(t, signer)
	if known, err := callKnown(t, identity, context.Background()); err != nil || known == nil || known.Signer != signer {
		t.Fatalf("maxAge 0 must serve the current identity: %v, %v", known, err)
	}
	lookup.setErr(tee.NotVerified(errors.New("tee: ResolveAppIdentity: notfound")))
	expireCachedLease(t)
	known, kerr := callKnown(t, identity, context.Background())
	_, cerr := identity.Current(context.Background(), 0)
	if known != nil || kerr == nil || !errors.Is(kerr, tee.ErrNotVerified) {
		t.Fatalf("maxAge 0 with NotFound: %v, %v", known, kerr)
	}
	if cerr == nil || !errors.Is(cerr, tee.ErrNotVerified) {
		t.Fatalf("maxAge 0 must match Current: %v", cerr)
	}
	lookup.setErr(errors.New("tapp away"))
	kerr = func() error {
		_, err := callKnown(t, identity, context.Background())
		return err
	}()
	if kerr == nil {
		t.Fatal("maxAge 0 with a plain outage must fail like Current")
	}
}

func TestKnownForgetsWhenACreateOrAStartHeardNotVerified(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, _, lookup, _ := knownIdentityFixture(t, signer)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup.setErr(tee.NotVerified(errors.New("tee: ResolveAppIdentity: notfound")))
	expireCachedLease(t)
	if _, err := identity.Current(context.Background(), 0); err == nil || !errors.Is(err, tee.ErrNotVerified) {
		t.Fatalf("the create or start path must report the word about the app: %v", err)
	}
	lookup.setErr(errors.New("tapp away"))
	if known, err := callKnown(t, identity, context.Background()); err == nil || known != nil {
		t.Fatalf("what a create or start heard must be forgotten: %v, %v", known, err)
	}
}

func TestKnownForgetsWhenABackgroundLookupBringsNotVerified(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, _, lookup, _ := knownIdentityFixture(t, signer)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	identitySetDuration(t, identity, "knownWaitLimit", 40*time.Millisecond)
	identitySetDuration(t, identity, "knownRetryLimit", 10*time.Millisecond)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	lookup.setBlock(hang)
	expireCachedLease(t)
	known, err := callKnown(t, identity, context.Background())
	if err != nil || known == nil || known.Signer != signer {
		t.Fatalf("a hung lookup must answer from memory first: %v, %v", known, err)
	}
	_, rets := lookup.counts()
	lookup.setErr(tee.NotVerified(errors.New("tee: ResolveAppIdentity: notfound")))
	close(hang)
	waitForReturns(t, lookup, rets+1)
	lookup.setErr(errors.New("tapp away"))
	if known, err := callKnown(t, identity, context.Background()); err == nil || known != nil {
		t.Fatalf("what the background lookup brought must be forgotten: %v, %v", known, err)
	}
}
