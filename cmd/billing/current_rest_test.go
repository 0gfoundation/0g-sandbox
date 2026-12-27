package main

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gin-gonic/gin"
)

type countingInstanceStub struct {
	*instanceStub
	reads atomic.Int64
}

func (s *countingInstanceStub) GetAppInstance(ctx context.Context, appID string) (uint64, common.Address, error) {
	s.reads.Add(1)
	return s.instanceStub.GetAppInstance(ctx, appID)
}

type signedRouter struct {
	r     *gin.Engine
	chain *countingInstanceStub
	other *ecdsa.PrivateKey
}

func (n *signedRouter) send(method string) int {
	req := httptest.NewRequest(method, "/account/api/sandbox", strings.NewReader("{}"))
	h, err := appauth.Sign(n.other, "broker", "prov-1", method, "/account/api/sandbox", []byte("{}"), nil, time.Now())
	if err != nil {
		return 0
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	n.r.ServeHTTP(w, req)
	return w.Code
}

func routerOfTheProvider(t *testing.T, lease time.Duration) (*signedRouter, *knownStubLookup, *moveClock) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	brokerKey, _ := crypto.GenerateKey()
	other, _ := crypto.GenerateKey()
	identity, stub, lookup, clock := knownIdentityFixture(t, crypto.PubkeyToAddress(brokerKey.PublicKey))
	chain := &countingInstanceStub{instanceStub: stub}
	identity.chain = chain
	identity.knownMaxAge = 24 * time.Hour
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: crypto.PubkeyToAddress(brokerKey.PublicKey), RegisteredAt: 100,
		TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(lease)})
	if _, err := identity.Known(context.Background()); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(auth.AppMiddleware(identity.rdb, "prov-1", newAppAuthResolver(identity), identity.KnownAppAuthResolver(),
		func(app string) bool { return app == "broker" }, time.Now))
	r.Any("/account/api/sandbox", func(c *gin.Context) { c.Status(200) })
	return &signedRouter{r: r, chain: chain, other: other}, lookup, clock
}

func TestALookupThatFailedRestsAtTheProvider(t *testing.T) {
	f, lookup, _ := routerOfTheProvider(t, time.Second)
	lookup.setErr(errors.New("the scan does not answer"))
	expireCachedLease(t)
	calls, _ := lookup.counts()
	reads := f.chain.reads.Load()
	for range 200 {
		f.send(http.MethodPost)
	}
	for range 200 {
		f.send(http.MethodGet)
	}
	after, _ := lookup.counts()
	if n := after - calls; n > 1 {
		t.Fatalf("200 creates and 200 lists began %d lookups while the lookup failed, want 1", n)
	}
	if n := f.chain.reads.Load() - reads; n > 2 {
		t.Fatalf("the registry was read %d times, want at most 2", n)
	}
}

func TestWhileAllIsWellRequestsShareTheReadsOfTheRegistry(t *testing.T) {
	f, lookup, clock := routerOfTheProvider(t, time.Hour)
	calls, _ := lookup.counts()
	reads := f.chain.reads.Load()
	for range 200 {
		f.send(http.MethodPost)
	}
	for range 200 {
		f.send(http.MethodGet)
	}
	after, _ := lookup.counts()
	if n := after - calls; n != 0 {
		t.Fatalf("%d lookups while all is well, want none", n)
	}
	if n := f.chain.reads.Load() - reads; n > 2 {
		t.Fatalf("400 requests read the registry %d times, want at most 2", n)
	}
	clock.Move(2 * time.Second)
	reads = f.chain.reads.Load()
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.send(http.MethodPost)
		}()
	}
	wg.Wait()
	if n := f.chain.reads.Load() - reads; n > 2 {
		t.Fatalf("50 requests at once read the registry %d times, want at most 2", n)
	}
}

func TestARegistrationChangeIsRefusedASecondLater(t *testing.T) {
	f, _, clock := routerOfTheProvider(t, time.Hour)
	f.chain.epoch = 200
	clock.Move(1100 * time.Millisecond)
	if code := f.send(http.MethodPost); code != http.StatusServiceUnavailable {
		t.Fatalf("the first request a second after the registration changed: %d, want 503", code)
	}
}

func TestTheRestHoldsForCurrentTooAndTheStatementIsAsBefore(t *testing.T) {
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	other := common.HexToAddress("0x2222222222222222222222222222222222222222")
	identity, _, lookup, _ := knownIdentityFixture(t, signer)
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: signer, RegisteredAt: 100,
		TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(time.Second)})
	ctx := context.Background()
	pins, _, err := identity.TLSPins(ctx, 0)
	if err != nil || len(pins) != 1 || pins[0] != "aabb" {
		t.Fatalf("the attestor's TLS statement while all is well: %v %v", pins, err)
	}
	if ok, err := identity.IsAppSigner(ctx, signer.Hex()); !ok || err != nil {
		t.Fatalf("the app signer while all is well: %v %v", ok, err)
	}
	if ok, err := identity.IsAppSigner(ctx, other.Hex()); ok || err != nil {
		t.Fatalf("another wallet: %v %v", ok, err)
	}
	expireCachedLease(t)
	lookup.setErr(errors.New("the scan does not answer"))
	calls, _ := lookup.counts()
	for range 5 {
		if ok, err := identity.IsAppSigner(ctx, signer.Hex()); ok || err == nil {
			t.Fatalf("an app signer check while the lookup fails: %v %v", ok, err)
		}
	}
	after, _ := lookup.counts()
	if n := after - calls; n > 1 {
		t.Fatalf("five signer checks began %d lookups, want 1", n)
	}
}
