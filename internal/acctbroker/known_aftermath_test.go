package acctbroker

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestANoIsNotRememberedButIsLookedUpAnew(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.failWith("prov-1", fmt.Errorf("%w: gone", ErrAppNotVerified))
	if code := f.postReply(1, f.provKey); code != http.StatusUnauthorized {
		t.Fatalf("report on a not-verified word: %d, want 401", code)
	}
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	f.clk.Step(time.Minute)
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("report of the next minute after the resolver answers well again: %d, want 200", code)
	}
}

func TestAKnownIdentityWhoseDayIsOverIsNone(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	f.clk.Set(verified.Add(25 * time.Hour))
	resolved, err := f.br.knownApp(t.Context(), "prov-1")
	if err == nil || resolved != nil {
		t.Fatalf("knownApp 25 h into the outage answered %+v, %v; want an error and no identity", resolved, err)
	}
	if code := f.postReply(1, f.provKey); code != http.StatusServiceUnavailable {
		t.Fatalf("report past the day: %d, want 503", code)
	}
}

func TestNothingIsAnsweredFromALookupWithdrawnByANo(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour), delay: 300 * time.Millisecond})
	done := make(chan int, 1)
	go func() { done <- f.postReply(1, f.provKey) }()
	time.Sleep(50 * time.Millisecond)
	f.br.forgetAppIdentity("prov-1")
	code := <-done
	if code != http.StatusUnauthorized {
		t.Fatalf("report whose lookup was withdrawn by a no: %d, want 401", code)
	}
	if signer := f.br.knownSigner("prov-1"); signer != "" {
		t.Fatalf("the withdrawn lookup left the identity %s in the cache", signer)
	}
	if _, ok := f.storedIdentityVerifiedAt(t, "prov-1"); ok {
		t.Fatal("the withdrawn lookup wrote a row")
	}
}
