package acctbroker

import (
	"context"
	"fmt"
	"testing"
	"time"
)

type r5RecordingAccount struct {
	calls chan [3]string
	cut   bool
}

func (a *r5RecordingAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

func (a *r5RecordingAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	if a.cut {
		<-ctx.Done()
		return Verdict{}, ctx.Err()
	}
	if ctx.Err() != nil {
		return Verdict{}, ctx.Err()
	}
	a.calls <- [3]string{accountID, principalID, keyID}
	return Verdict{Serve: true, PrincipalID: principalID, KeyID: keyID,
		Scopes: []Scope{{Kind: "account", ID: accountID}}}, nil
}

func (a *r5RecordingAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (a *r5RecordingAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *r5RecordingAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func r5SeedOpenTriple(t *testing.T, f *usageFixture, i int, refreshedAt int64) {
	t.Helper()
	id := fmt.Sprintf("ord-r5a-%d", i)
	sbx := fmt.Sprintf("sbx-r5a-%d", i)
	acc := fmt.Sprintf("acc-r5a-%d", i)
	now := f.br.Now().Unix()
	if err := f.store.CreateOrder(context.Background(), &Order{
		ID: id, ProviderAppID: "prov-1", SandboxID: sbx, AccountID: acc, PrincipalID: "pr-1", KeyID: "key-1",
		CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  openOrder(id, "prov-1", sbx, acc, "pr-1", "key-1").Rate,
		State: OrderOpen, CreatedAt: now - 7200, UpdatedAt: now - 7200, OpenedAt: now - 7200,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE listings SET first_listed_at=? WHERE app_id='prov-1'`, now-7200); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: acc, PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: refreshedAt,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestR5RefresherPicksTheOldestVerdictsFirstAndBoundsTheBatch(t *testing.T) {
	f := r4P4Fixture(t)
	now := f.br.Now().Unix()
	acct := &r5RecordingAccount{calls: make(chan [3]string, 64)}
	f.br.Accounts = acct
	for i := 0; i < 10; i++ {
		r5SeedOpenTriple(t, f, i, now-30*60+int64(i)*60)
	}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	for range 8 {
		select {
		case c := <-acct.calls:
			read[c[0]] = true
		case <-time.After(3 * time.Second):
			t.Fatal("the refresher made too few reads")
		}
	}
	select {
	case c := <-acct.calls:
		t.Fatalf("the refresher read more than the batch: %v", c)
	case <-time.After(200 * time.Millisecond):
	}
	if !read["acc-r5a-0"] {
		t.Fatalf("the oldest verdict was not read: %v", read)
	}
	if read["acc-r5a-8"] || read["acc-r5a-9"] {
		t.Fatalf("the refresher read newer verdicts before the oldest: %v", read)
	}
}

func TestR5DeadlineCutReadIsNotABackedOffFailure(t *testing.T) {
	f := r4P4Fixture(t)
	now := f.br.Now().Unix()
	acct := &r5RecordingAccount{calls: make(chan [3]string, 64), cut: true}
	f.br.Accounts = acct
	r5SeedOpenTriple(t, f, 0, now-30*60)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := f.br.RefreshOpenOrderTriples(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.br.refreshBackoff.due(tripleKey{"acc-r5a-0", "pr-1", "key-1"}, f.br.Now().Add(30*time.Second)) {
		t.Fatal("a read cut off by the pass deadline was backed off")
	}
}

func TestR5RefresherBackoffCapsAtFiveMinutes(t *testing.T) {
	var rb refreshBackoff
	k := tripleKey{"acc", "pr", "key"}
	t0 := time.Unix(1800000000, 0)
	for i := 0; i < 10; i++ {
		rb.record(k, true, t0)
	}
	if next := rb.next[k]; next.Sub(t0) > 5*time.Minute {
		t.Fatalf("backoff = %s past the failure, want at most 5 minutes", next.Sub(t0))
	}
	if !rb.due(k, t0.Add(5*time.Minute)) {
		t.Fatal("the backoff exceeded five minutes")
	}
}

func TestR5UsageSnapshotLoadsOnlyTheNamedOrdersTriples(t *testing.T) {
	f := newUsageFixture(t)
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-extra", "prov-1", "sbx-extra", "acc-9", "pr-9", "key-9")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-9", PrincipalID: "pr-9", KeyID: "key-9", Serve: true, RefreshedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	snap, err := f.store.UsageSnapshot(context.Background(), "prov-1", 1799999940, []string{"ord-1"}, []string{"sbx-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.triples) != 1 {
		t.Fatalf("the snapshot loaded %d triples; only the named orders' triple is allowed", len(snap.triples))
	}
	if _, ok := snap.triples[[3]string{"acc-1", "pr-1", "key-1"}]; !ok {
		t.Fatalf("the named order's own triple missing: %v", snap.triples)
	}
}
