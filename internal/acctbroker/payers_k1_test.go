package acctbroker

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"
)

type p1Client struct {
	mu             sync.Mutex
	lookups        []string
	answered       []string
	lookupFails    bool
	lookupDeadline time.Time
	verdictCalls   int
	keys           map[string]Key
	verdicts       map[string]Verdict
}

func (c *p1Client) LookupKey(ctx context.Context, address string) (Key, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookups = append(c.lookups, address)
	if d, ok := ctx.Deadline(); ok {
		c.lookupDeadline = d
	}
	if c.lookupFails {
		return Key{}, errors.New("p1: account service down")
	}
	k, ok := c.keys[address]
	if !ok {
		return Key{}, ErrKeyUnknown
	}
	return k, nil
}

func (c *p1Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.verdictCalls++
	c.answered = append(c.answered, accountID+"/"+principalID+"/"+keyID)
	return c.verdicts[accountID+"/"+principalID+"/"+keyID], nil
}

func (c *p1Client) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, c.Verdict, entries)
}

func (c *p1Client) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (c *p1Client) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (c *p1Client) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func p1Fixture(t *testing.T) (*usageFixture, *p1Client) {
	t.Helper()
	f := newUsageFixture(t)
	c := &p1Client{
		keys:     map[string]Key{},
		verdicts: map[string]Verdict{"acc-1/pr-1/key-1": {Serve: true}, "acc-2/pr-2/key-2": {Serve: true}},
	}
	f.br.Accounts = c
	return f, c
}

func p1Wallet(t *testing.T, f *usageFixture, orderID, address string) {
	t.Helper()
	if _, err := f.store.db.Exec(`UPDATE orders SET key_address=? WHERE id=?`, address, orderID); err != nil {
		t.Fatal(err)
	}
}

func p1KeyState(t *testing.T, f *usageFixture, keyID string) (usable int64, refreshedAt int64, ok bool) {
	t.Helper()
	err := f.store.db.QueryRow(`SELECT usable, refreshed_at FROM key_states WHERE key_id=?`, keyID).
		Scan(&usable, &refreshedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return usable, refreshedAt, true
}

func p1Serve(t *testing.T, f *usageFixture, acc, principal, key string) bool {
	t.Helper()
	var serve int64
	err := f.store.db.QueryRow(`SELECT serve FROM triple_verdicts WHERE account_id=? AND principal_id=? AND key_id=?`,
		acc, principal, key).Scan(&serve)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return serve != 0
}

func p1UsableKey(verdict Verdict) Key {
	return Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Products: []string{"sandbox"}, Verdict: &verdict}
}

func TestP1ThePassReadsThePayerByItsWallet(t *testing.T) {
	f, c := p1Fixture(t)
	c.keys["0xwallet-a"] = p1UsableKey(Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"})
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.lookups) != 1 || c.lookups[0] != "0xwallet-a" {
		t.Fatalf("the pass looked up %v, want one lookup of the wallet", c.lookups)
	}
	usable, _, ok := p1KeyState(t, f, "key-1")
	if !ok || usable != 1 {
		t.Fatalf("the stored key is usable=%d ok=%v, want 1 true", usable, ok)
	}
	if !p1Serve(t, f, "acc-1", "pr-1", "key-1") {
		t.Fatal("the verdict the lookup brought was not stored")
	}
}

func TestP1ASuspendedWalletStopsTheKeyUntilItIsLifted(t *testing.T) {
	f, c := p1Fixture(t)
	clock := &clockBox{t: f.br.Now()}
	f.br.Now = clock.Now
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	suspended := p1UsableKey(Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"})
	suspended.Suspended = true
	c.keys["0xwallet-a"] = suspended
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if usable, _, ok := p1KeyState(t, f, "key-1"); !ok || usable != 0 {
		t.Fatalf("after suspension the key is usable=%d ok=%v, want 0 true", usable, ok)
	}
	c.keys["0xwallet-a"] = p1UsableKey(Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"})
	clock.advance(6 * time.Minute)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if usable, _, ok := p1KeyState(t, f, "key-1"); !ok || usable != 1 {
		t.Fatalf("after the lift the key is usable=%d ok=%v, want 1 true", usable, ok)
	}
}

func TestP1AnUnknownWalletMakesTheStoredKeyUnusable(t *testing.T) {
	f, _ := p1Fixture(t)
	p1Wallet(t, f, "ord-1", "0xwallet-gone")
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if usable, _, ok := p1KeyState(t, f, "key-1"); !ok || usable != 0 {
		t.Fatalf("an unknown wallet left the key usable=%d ok=%v, want 0 true", usable, ok)
	}
}

func TestP1AWalletThatIsNowAnotherKeyMakesTheStoredKeyUnusable(t *testing.T) {
	f, c := p1Fixture(t)
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	other := p1UsableKey(Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"})
	other.KeyID = "key-2"
	c.keys["0xwallet-a"] = other
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if usable, _, ok := p1KeyState(t, f, "key-1"); !ok || usable != 0 {
		t.Fatalf("a wallet that answers another key id left the stored key usable=%d ok=%v, want 0 true", usable, ok)
	}
}

func TestP1AFailingServiceLeavesTheStoredStateAsItWas(t *testing.T) {
	f, c := p1Fixture(t)
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-1", Usable: true, BegunAt: 1700000000}); err != nil {
		t.Fatal(err)
	}
	c.lookupFails = true
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.lookups) != 1 {
		t.Fatalf("the pass did not try the wallet: %v", c.lookups)
	}
	usable, refreshedAt, ok := p1KeyState(t, f, "key-1")
	if !ok || usable != 1 || refreshedAt != 1700000000 {
		t.Fatalf("a failed lookup changed the stored key: usable=%d refreshed=%d ok=%v", usable, refreshedAt, ok)
	}
}

func TestP1AnOrderWithoutAWalletAsksItsVerdictByIds(t *testing.T) {
	f, c := p1Fixture(t)
	if _, err := f.store.db.Exec(`DELETE FROM triple_verdicts`); err != nil {
		t.Fatal(err)
	}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.verdictCalls != 2 {
		t.Fatalf("the pass asked %d verdicts by ids, want 2", c.verdictCalls)
	}
	for _, a := range c.lookups {
		t.Fatalf("an order without a wallet was looked up by %q", a)
	}
	if _, _, ok := p1KeyState(t, f, "key-2"); ok {
		t.Fatal("the key of an order without a wallet was written")
	}
}

func TestP1TheWalletLookupHasFiveSeconds(t *testing.T) {
	f, c := p1Fixture(t)
	c.keys["0xwallet-a"] = p1UsableKey(Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"})
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.lookupDeadline.IsZero() || c.lookupDeadline.After(time.Now().Add(keyLookupLimit)) {
		t.Fatalf("the wallet lookup deadline %v is not within %v", c.lookupDeadline, keyLookupLimit)
	}
}
