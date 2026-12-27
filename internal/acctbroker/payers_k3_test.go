package acctbroker

import (
	"context"
	"sync"
	"testing"
	"time"
)

func p3TripleRow(t *testing.T, f *usageFixture) TripleVerdict {
	t.Helper()
	rows, err := f.store.db.Query(`SELECT serve, reason, refreshed_at, cursor FROM triple_verdicts
		WHERE account_id='acc-1' AND principal_id='pr-1' AND key_id='key-1'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("no stored triple verdict")
	}
	var serve int64
	var tv TripleVerdict
	if err := rows.Scan(&serve, &tv.Reason, &tv.RefreshedAt, &tv.Cursor); err != nil {
		t.Fatal(err)
	}
	tv.AccountID, tv.PrincipalID, tv.KeyID = "acc-1", "pr-1", "key-1"
	tv.Serve = serve != 0
	return tv
}

func p3KeyRow(t *testing.T, f *usageFixture) (usable int64, refreshedAt int64, cursor int64) {
	t.Helper()
	err := f.store.db.QueryRow(`SELECT usable, refreshed_at, cursor FROM key_states WHERE key_id='key-1'`).
		Scan(&usable, &refreshedAt, &cursor)
	if err != nil {
		t.Fatal(err)
	}
	return usable, refreshedAt, cursor
}

func TestP3SetTripleVerdictGuardsAgainstALateAnswer(t *testing.T) {
	f, _ := p1Fixture(t)
	seed := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Serve: true, Reason: "serve", RefreshedAt: 1000, WrittenAt: 1005, Cursor: 5}
	if err := f.store.SetTripleVerdict(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	late := func(begun int64, cursor int64) TripleVerdict {
		return TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
			Serve: false, Reason: "stop", RefreshedAt: begun, WrittenAt: begun + 1, Cursor: cursor}
	}
	if err := f.store.SetTripleVerdict(context.Background(), late(1004, 4)); err != nil {
		t.Fatal(err)
	}
	if got := p3TripleRow(t, f); got.Serve != seed.Serve || got.Reason != seed.Reason || got.Cursor != seed.Cursor {
		t.Fatalf("a smaller cursor that began before the stored one was written changed the row: %+v", got)
	}
	if err := f.store.SetTripleVerdict(context.Background(), late(1006, 4)); err != nil {
		t.Fatal(err)
	}
	if got := p3TripleRow(t, f); got.Serve || got.Reason != "stop" || got.RefreshedAt != 1006 || got.Cursor != 4 {
		t.Fatalf("an answer that began after the stored one was written did not replace the row: %+v", got)
	}
}

func TestP3SetKeyStateGuardsAgainstALateAnswer(t *testing.T) {
	f, _ := p1Fixture(t)
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-1", Usable: true, BegunAt: 1000, WrittenAt: 1005, Cursor: 5}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-1", BegunAt: 1004, WrittenAt: 1005, Cursor: 4}); err != nil {
		t.Fatal(err)
	}
	if usable, refreshedAt, cursor := p3KeyRow(t, f); usable != 1 || refreshedAt != 1000 || cursor != 5 {
		t.Fatalf("a smaller cursor that began before the stored one was written changed the key: usable=%d refreshed=%d cursor=%d", usable, refreshedAt, cursor)
	}
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-1", BegunAt: 1006, WrittenAt: 1007, Cursor: 4}); err != nil {
		t.Fatal(err)
	}
	if usable, refreshedAt, cursor := p3KeyRow(t, f); usable != 0 || refreshedAt != 1006 || cursor != 4 {
		t.Fatalf("an answer that began after the stored one was written did not replace the key: usable=%d refreshed=%d cursor=%d", usable, refreshedAt, cursor)
	}
}

func TestP3StartOrderGuardsItsVerdictAgainstALateAnswer(t *testing.T) {
	f, _ := p1Fixture(t)
	seed := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Serve: true, Reason: "serve", RefreshedAt: 1000, WrittenAt: 1005, Cursor: 5}
	if err := f.store.SetTripleVerdict(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	payer := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Serve: false, Reason: "stop", RefreshedAt: 1004, WrittenAt: 1004, Cursor: 4}
	if _, err := f.store.StartOrder(context.Background(), "ord-1", payer, KeyState{}, "0xwallet-a", false, 0, payer.RefreshedAt); err != nil {
		t.Fatal(err)
	}
	if got := p3TripleRow(t, f); got.Serve != seed.Serve || got.Reason != seed.Reason || got.Cursor != seed.Cursor {
		t.Fatalf("a start whose answer began before the stored one was written changed the verdict: %+v", got)
	}
	payer.RefreshedAt, payer.WrittenAt = 1006, 1006
	if _, err := f.store.StartOrder(context.Background(), "ord-1", payer, KeyState{}, "0xwallet-a", false, 0, payer.RefreshedAt); err != nil {
		t.Fatal(err)
	}
	if got := p3TripleRow(t, f); got.Serve || got.Reason != "stop" {
		t.Fatalf("a start whose answer began after the stored one was written did not replace the verdict: %+v", got)
	}
}

func TestP3ReportVerdictsTakeTheTimeTheReportWasSent(t *testing.T) {
	f, _ := p1Fixture(t)
	seed := TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Serve: false, Reason: "no_funds", RefreshedAt: 1000, WrittenAt: 1005, Cursor: 5}
	if err := f.store.SetTripleVerdict(context.Background(), seed); err != nil {
		t.Fatal(err)
	}
	triples := []TripleVerdict{{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"}}
	v := Verdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, Cursor: 4}
	if err := f.store.MarkOutboxOutcomes(context.Background(), nil, f.br.verdictsOfAnswer([]Verdict{v}, triples, 1004), 1004); err != nil {
		t.Fatal(err)
	}
	if got := p3TripleRow(t, f); got.Serve != seed.Serve || got.Reason != seed.Reason || got.Cursor != seed.Cursor {
		t.Fatalf("a report verdict with an older cursor that began before the stored one was written changed the row: %+v", got)
	}
	if err := f.store.MarkOutboxOutcomes(context.Background(), nil, f.br.verdictsOfAnswer([]Verdict{v}, triples, 1006), 1006); err != nil {
		t.Fatal(err)
	}
	if got := p3TripleRow(t, f); !got.Serve || got.RefreshedAt != 1006 || got.Cursor != 4 {
		t.Fatalf("a report verdict that began after the stored one was written did not replace the row: %+v", got)
	}
}

type k3HeldClient struct {
	mu       sync.Mutex
	release  chan struct{}
	held     bool
	heldDone bool
}

func (c *k3HeldClient) LookupKey(ctx context.Context, address string) (Key, error) {
	c.mu.Lock()
	held := c.held && !c.heldDone
	if held {
		c.heldDone = true
	}
	c.mu.Unlock()
	if held {
		select {
		case <-c.release:
		case <-ctx.Done():
			return Key{}, ctx.Err()
		}
		v := Verdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, Cursor: 1}
		return Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Cursor: 1,
			Products: []string{"sandbox"}, Verdict: &v}, nil
	}
	v := Verdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: false, Reason: "no_funds", Cursor: 2}
	return Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Cursor: 2,
		Products: []string{"sandbox"}, Verdict: &v}, nil
}

func (c *k3HeldClient) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return Verdict{AccountID: accountID, PrincipalID: principalID, KeyID: keyID, Serve: true}, nil
}

func (c *k3HeldClient) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, c.Verdict, entries)
}

func (c *k3HeldClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (c *k3HeldClient) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (c *k3HeldClient) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func TestP3ASlowServeDoesNotWinOverAStopStoredMeanwhile(t *testing.T) {
	f, _ := p1Fixture(t)
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	held := &k3HeldClient{release: make(chan struct{})}
	held.held = true
	f.br.Accounts = held
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	p := payer{account: "acc-1", principal: "pr-1", key: "key-1", address: "0xwallet-a"}
	done := make(chan error, 1)
	go func() { done <- f.br.readPayer(context.Background(), p) }()
	time.Sleep(100 * time.Millisecond)
	clock.advance(10 * time.Second)
	if err := f.br.readPayer(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if got := p3TripleRow(t, f); got.Serve || got.Reason != "no_funds" {
		t.Fatalf("the stop that arrived first was not stored: %+v", got)
	}
	close(held.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := p3TripleRow(t, f); got.Serve || got.Reason != "no_funds" || got.Cursor != 2 {
		t.Fatalf("the slow serve won over the newer stop: %+v", got)
	}
}
