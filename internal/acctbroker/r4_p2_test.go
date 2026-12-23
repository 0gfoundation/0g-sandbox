package acctbroker

import (
	"context"
	"testing"
	"time"
)

func r4P2Fixture(t *testing.T) (*userFixture, *k6Clock) {
	t.Helper()
	f := newUserFixture(t)
	f.addListings()
	cl := &k6Clock{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	return f, cl
}

func TestR4DoneDeleteIsNeverSentAgain(t *testing.T) {
	f, cl := r4P2Fixture(t)
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-r4a", "prov-1", "sbx-r4a", []byte(`{}`), cl.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.prov1.deletes.Load(); got != 1 {
		t.Fatalf("delete sent %d times, want 1", got)
	}
	for i := 0; i < 3; i++ {
		cl.advance(90 * time.Second)
		if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.prov1.deletes.Load(); got != 1 {
		t.Fatalf("a finished delete was sent again: %d sends, want 1", got)
	}
}

func TestR4EnqueueDeleteNoOpOnceARowExists(t *testing.T) {
	f, cl := r4P2Fixture(t)
	now := cl.Now().Unix()
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-r4b", "prov-1", "sbx-r4b", []byte(`{}`), now); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-r4b", "prov-1", "sbx-r4b", []byte(`{}`), now+60); err != nil {
		t.Fatal(err)
	}
	var rows int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM provider_deletes`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("provider_deletes rows = %d for one order, want 1", rows)
	}
}

type r4BlockingGateway struct {
	release chan struct{}
}

func (g *r4BlockingGateway) Forward(ctx context.Context, listing *Listing, method, path string, body, payload []byte) (int, []byte, error) {
	<-g.release
	return 0, nil, nil
}

func TestR4HangingDeleteDoesNotHoldThePassOrOtherLoops(t *testing.T) {
	f, cl := r4P2Fixture(t)
	f.br.PassDeadline = 300 * time.Millisecond
	gate := &r4BlockingGateway{release: make(chan struct{})}
	f.br.ProviderGateway = gate
	defer close(gate.release)
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-r4c", "prov-1", "sbx-r4c", []byte(`{}`), cl.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- f.br.ProcessProviderDeletes(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a hanging provider delete held the delete pass past its deadline")
	}
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		_ = f.br.PollFeed(context.Background())
	}()
	select {
	case <-pollDone:
	case <-time.After(3 * time.Second):
		t.Fatal("a hanging provider delete delayed a feed poll")
	}
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		_ = f.br.DrainOutbox(context.Background(), 100)
	}()
	select {
	case <-drainDone:
	case <-time.After(3 * time.Second):
		t.Fatal("a hanging provider delete delayed an outbox drain")
	}
}
