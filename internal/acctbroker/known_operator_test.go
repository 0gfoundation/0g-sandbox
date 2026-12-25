package acctbroker

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func notVerifiedWordOfTheDay() error {
	return fmt.Errorf("%w: the app is gone", ErrAppNotVerified)
}

type heldIdentityStore struct {
	*SQLiteStore
	entered chan struct{}
	passed  chan struct{}
	gate    chan struct{}
	writes  atomic.Int64
}

func (s *heldIdentityStore) StoreAppIdentity(ctx context.Context, appID, signer string, pins []string, verifiedAt int64) error {
	s.writes.Add(1)
	s.entered <- struct{}{}
	<-s.gate
	err := s.SQLiteStore.StoreAppIdentity(ctx, appID, signer, pins, verifiedAt)
	s.passed <- struct{}{}
	return err
}

func TestTheIdentityWriteOfALookupCannotOutliveANo(t *testing.T) {
	f := newKnownOutage(t)
	held := &heldIdentityStore{SQLiteStore: f.store, entered: make(chan struct{}, 4), passed: make(chan struct{}, 4), gate: make(chan struct{}, 1)}
	held.gate <- struct{}{}
	f.br.Store = held
	verified := f.warm(t)
	select {
	case <-held.passed:
	case <-time.After(5 * time.Second):
		t.Fatal("the write of the warm identity table never ended")
	}
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.failWith("prov-1", notVerifiedWordOfTheDay())
	if code := f.postReply(1, f.provKey); code != http.StatusUnauthorized {
		t.Fatalf("report on a no: %d", code)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, ok := f.storedIdentityVerifiedAt(t, "prov-1"); ok && time.Now().Before(deadline); _, ok = f.storedIdentityVerifiedAt(t, "prov-1") {
		time.Sleep(2 * time.Millisecond)
	}
	f.clk.Step(time.Minute)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	go func() { _, _ = f.br.resolveAnew("prov-1") }()
	deadline = time.Now().Add(5 * time.Second)
	for held.writes.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if held.writes.Load() < 2 {
		t.Fatal("the write of the new identity table never began")
	}
	forgotten := make(chan struct{})
	go func() {
		f.br.forgetAppIdentity("prov-1")
		close(forgotten)
	}()
	time.Sleep(50 * time.Millisecond)
	held.gate <- struct{}{}
	select {
	case <-held.passed:
	case <-time.After(5 * time.Second):
		t.Fatal("the held write never ended")
	}
	select {
	case <-forgotten:
	case <-time.After(5 * time.Second):
		t.Fatal("the forget never ended")
	}
	if signer := f.br.knownSigner("prov-1"); signer != "" {
		t.Fatalf("the identity %s is still remembered in the cache", signer)
	}
	f.br.identityBook().mu.Lock()
	_, still := f.br.identityBook().apps["prov-1"]
	f.br.identityBook().mu.Unlock()
	if still {
		t.Fatal("the identity is still remembered in the book")
	}
	if _, ok := f.storedIdentityVerifiedAt(t, "prov-1"); ok {
		t.Fatal("a write that was under way before the no wrote the old identity back")
	}
}

func TestALookupThatBeginsAfterANoIsKept(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.failWith("prov-1", notVerifiedWordOfTheDay())
	if code := f.postReply(1, f.provKey); code != http.StatusUnauthorized {
		t.Fatalf("report on a no: %d", code)
	}
	f.clk.Step(time.Minute)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	if _, err := f.br.resolveAnew("prov-1"); err != nil {
		t.Fatal(err)
	}
	f.settled()
	if _, ok := f.storedIdentityVerifiedAt(t, "prov-1"); !ok {
		t.Fatal("a lookup that began after the no was not kept")
	}
	if signer := f.br.knownSigner("prov-1"); signer == "" {
		t.Fatal("a lookup that began after the no was not kept in memory")
	}
}

func TestServeKnownRefusesNoIdentityOfAnApp(t *testing.T) {
	f := newKnownOutage(t)
	f.warm(t)
	f.br.forgetAppIdentity("prov-1")
	f.outage()
	if _, err := f.br.resolveAnew("prov-1"); err == nil {
		t.Fatal("the outage did not fail the lookup")
	}
	resolved, err := f.br.serveKnown("prov-1", knownIdentity{}, nil, f.br.Now())
	if resolved != nil && err == nil && len(resolved.tlsPins) == 0 {
		t.Fatal("serveKnown answered with no identity at all after a no")
	}
}

func TestAFailedReadOfTheFirstStopIsLogged(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	f, _, clock := accFixture(t)
	f.store.db.Exec(`DROP TABLE triple_verdicts`)
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.Accounts = failingFeedOfDay{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		f.br.FollowFeed(ctx, nil)
		close(done)
	}()
	clock.to(accT0 + 5*60 + 1)
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if alerts := rec.ofKind(alert.KindAccountUnreachable); len(alerts) > 0 {
			break
		}
		clock.to(clock.at.Load() + 60)
		time.Sleep(2 * time.Millisecond)
	}
	if rec.ofKind(alert.KindAccountUnreachable) == nil {
		t.Fatal("the unreachable alert never came")
	}
	for _, line := range logs.TakeAll() {
		if strings.Contains(line.Message, "first stop") {
			return
		}
	}
	t.Fatal("the unreadable first stop was dropped without a word")
}
