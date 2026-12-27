package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acctbroker "github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

type k5HeldFeed struct {
	called        atomic.Bool
	hold          chan struct{}
	verdictOn     chan struct{}
	verdictIn     chan struct{}
	verdictOnOnce sync.Once
}

func (h *k5HeldFeed) LookupKey(ctx context.Context, address string) (acctbroker.Key, error) {
	return acctbroker.Key{}, acctbroker.ErrKeyUnknown
}

func (h *k5HeldFeed) Verdict(ctx context.Context, accountID, principalID, keyID string) (acctbroker.Verdict, error) {
	if h.verdictOn != nil {
		h.verdictOnOnce.Do(func() { close(h.verdictOn) })
		<-h.verdictIn
	}
	return acctbroker.Verdict{Serve: true}, nil
}

func (h *k5HeldFeed) Verdicts(ctx context.Context, entries []acctbroker.VerdictEntry) ([]acctbroker.VerdictAnswer, error) {
	return verdictsOneByOne(ctx, h.Verdict, entries)
}

func (h *k5HeldFeed) ReportUsage(ctx context.Context, items []acctbroker.UsageItemReport) ([]acctbroker.ItemOutcome, []acctbroker.Verdict, error) {
	return nil, nil, nil
}

func (h *k5HeldFeed) Feed(ctx context.Context, cursor string) ([]acctbroker.AccountEvent, string, error) {
	h.called.Store(true)
	if h.hold != nil {
		<-h.hold
	}
	if cursor == "0" {
		cursor = ""
		return nil, cursor, nil
	}
	return []acctbroker.AccountEvent{{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"}}, "0", nil
}

func (h *k5HeldFeed) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func k5Broker(t *testing.T, feed *k5HeldFeed) *acctbroker.Broker {
	t.Helper()
	store, err := acctbroker.OpenSQLite(t.TempDir() + "/k5.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	err = store.CreateOrder(context.Background(), &acctbroker.Order{ID: "ord-1", ProviderAppID: "prov-1",
		SandboxID: "sbx-1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		CPU: 1, MemGB: 1, DiskGB: 1, State: acctbroker.OrderOpen,
		CreatedAt: 1800000000, UpdatedAt: 1800000000, OpenedAt: 1800000000 - 7200})
	if err != nil {
		t.Fatal(err)
	}
	return &acctbroker.Broker{Store: store, Now: func() time.Time { return time.Unix(1800000000, 0) }, Accounts: feed}
}

func TestP5AStopDoesNotWaitForTheCallThatIsHeldOpen(t *testing.T) {
	held := make(chan struct{})
	defer close(held)
	feed := &k5HeldFeed{hold: held}
	br := k5Broker(t, feed)
	var tr passTracker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		br.FollowFeed(ctx, feedPass{&tr})
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !feed.called.Load() {
		time.Sleep(2 * time.Millisecond)
	}
	if !feed.called.Load() {
		t.Fatal("the feed was never asked")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the loop did not end within a second with a call held open")
	}
	closed := make(chan struct{})
	go func() {
		tr.close(2 * time.Second)
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("the stop waited for the call that was held open")
	}
}

func TestP5AStopWaitsForTheTurnThatIsStoring(t *testing.T) {
	verdictOn := make(chan struct{})
	verdictIn := make(chan struct{})
	feed := &k5HeldFeed{verdictOn: verdictOn, verdictIn: verdictIn}
	br := k5Broker(t, feed)
	var tr passTracker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { br.FollowFeed(ctx, feedPass{&tr}) }()
	select {
	case <-verdictOn:
	case <-time.After(5 * time.Second):
		t.Fatal("the storing turn never began")
	}
	closed := make(chan struct{})
	go func() {
		tr.close(5 * time.Second)
		close(closed)
	}()
	select {
	case <-closed:
		t.Fatal("the stop did not wait for the storing turn")
	case <-time.After(time.Second):
	}
	close(verdictIn)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the stop never finished after the storing turn ended")
	}
}
