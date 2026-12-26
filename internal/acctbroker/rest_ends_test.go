package acctbroker

import (
	"errors"
	"testing"
	"time"
)

func TestALookupThatWorkedEndsTheRest(t *testing.T) {
	f := newKnownOutage(t)
	f.res.failWith("prov-1", errors.New("the scan does not answer"))
	if _, err := f.br.resolveApp(t.Context(), "prov-1"); err == nil {
		t.Fatal("the lookup did not fail")
	}
	soon := scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Second)}
	f.res.set("prov-1", soon)
	if _, err := f.br.resolveAnew("prov-1"); err != nil {
		t.Fatal(err)
	}
	f.clk.Step(2 * time.Second)
	soon.expires = f.br.Now().Add(time.Hour)
	f.res.set("prov-1", soon)
	if _, err := f.br.resolveApp(t.Context(), "prov-1"); err != nil {
		t.Fatalf("two seconds after a lookup that worked the failure before it still counts: %v", err)
	}
}

func TestARenewalForWhoeverGoesByTheLastIdentityRestsToo(t *testing.T) {
	f := newKnownOutage(t)
	if _, err := f.br.knownApp(t.Context(), "prov-1"); err != nil {
		t.Fatal(err)
	}
	f.clk.Step(25 * time.Second)
	f.res.failWith("prov-1", errors.New("the scan does not answer"))
	before := f.res.calls.Load()
	for i := range 20 {
		if _, err := f.br.knownApp(t.Context(), "prov-1"); err != nil {
			t.Fatalf("request %d while the identity is current: %v", i, err)
		}
		f.waitRenewalDone(t, "prov-1")
	}
	if n := f.res.calls.Load() - before; n != 1 {
		t.Fatalf("20 requests at the end of a lease began %d renewals, want 1", n)
	}
	f.clk.Step(5 * time.Second)
	if _, err := f.br.knownApp(t.Context(), "prov-1"); err != nil {
		t.Fatal(err)
	}
	f.waitRenewalDone(t, "prov-1")
	if n := f.res.calls.Load() - before; n != 2 {
		t.Fatalf("five seconds later the renewal began %d more times, want once", n-1)
	}
}

func TestTheBrokersOwnCheckAsksWhileOthersRest(t *testing.T) {
	f := newKnownOutage(t)
	l, err := f.store.GetBriefListing(t.Context(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	f.res.failWith("prov-1", errors.New("the scan does not answer"))
	if got := f.br.inspect(t.Context(), *l, l.URL); got.note != noteIdentityFailed {
		t.Fatalf("the check while the scan is away: %q", got.note)
	}
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	if got := f.br.inspect(t.Context(), *l, l.URL); got.note != "" {
		t.Fatalf("the broker's own check rests after a failure: %q", got.note)
	}
}

func TestV3APayerWhoseOrderIsBeingPlacedStays(t *testing.T) {
	s := v3Store(t)
	base := int64(1800000000)
	v3Triple(t, s, "acc-1", "pr-1", "key-1", "", base)
	v3KeyState(t, s, "key-1", base)
	v3Order(t, s, "ord-1", OrderPlacing, "acc-1", "pr-1", "key-1", base+7000)
	v3Clean(t, s, base+7200)
	if triples, keys := v3Counts(t, s); triples != 1 || keys != 1 {
		t.Fatalf("while the order is being placed: %d triples, %d key states, want both kept", triples, keys)
	}
}
