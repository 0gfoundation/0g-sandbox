package acctbroker

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type r5HangingGateway struct {
	entries atomic.Int64
	release chan struct{}
	once    sync.Once
}

func (g *r5HangingGateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	g.entries.Add(1)
	<-g.release
	return http.StatusServiceUnavailable, []byte(`{}`), nil
}

func (g *r5HangingGateway) shutdown() { g.once.Do(func() { close(g.release) }) }

func r5DueDeletes(t *testing.T, f *userFixture, n int) []int64 {
	t.Helper()
	now := f.br.Now().Unix()
	ids := []int64{}
	for i := 0; i < n; i++ {
		if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-r5c-"+string(rune('a'+i)), "prov-1", "sbx-r5c-"+string(rune('a'+i)), []byte(`{}`), now); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := f.store.db.Query(`SELECT id FROM provider_deletes WHERE done=0`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	return ids
}

func TestR5SlotWaitHonoursThePassDeadline(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.PassDeadline = 300 * time.Millisecond
	gate := &r5HangingGateway{release: make(chan struct{})}
	f.br.ProviderGateway = gate
	defer gate.shutdown()
	r5DueDeletes(t, f, perProviderInflight+1)
	done := make(chan error, 1)
	go func() { done <- f.br.ProcessProviderDeletes(context.Background()) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("waiting for a provider slot held the delete pass past its deadline")
	}
}

func TestR5AttemptIsSavedWithAContextThatOutlivesThePass(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.PassDeadline = 50 * time.Millisecond
	gate := &r5HangingGateway{release: make(chan struct{})}
	f.br.ProviderGateway = gate
	defer gate.shutdown()
	r5DueDeletes(t, f, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := f.br.ProcessProviderDeletes(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	gate.shutdown()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var attempts int64
		if err := f.store.db.QueryRow(`SELECT attempts FROM provider_deletes WHERE done=0`).Scan(&attempts); err == nil && attempts == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the straggler's attempt was not saved after its pass context expired")
}

func TestR5TwoDeletePassesNeverSendTheSameDeleteAtOnce(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.PassDeadline = 100 * time.Millisecond
	gate := &r5HangingGateway{release: make(chan struct{})}
	f.br.ProviderGateway = gate
	defer gate.shutdown()
	r5DueDeletes(t, f, 1)
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gate.entries.Load(); got != 1 {
		t.Fatalf("two passes sent %d forwards for one delete, want 1", got)
	}
}
