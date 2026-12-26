package acctbroker

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

type p4FeedClient struct {
	p1Client
	events []AccountEvent
	served int
}

func (c *p4FeedClient) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	if cursor != c.nextCursor() {
		return nil, c.nextCursor(), nil
	}
	c.served++
	return c.events, c.nextCursor(), nil
}

func (c *p4FeedClient) nextCursor() string {
	if c.served == 0 {
		return ""
	}
	return "0"
}

func p4Fixture(t *testing.T, events ...AccountEvent) (*usageFixture, *p4FeedClient) {
	t.Helper()
	c := &p4FeedClient{events: events}
	c.keys = map[string]Key{}
	c.verdicts = map[string]Verdict{}
	f := newUsageFixture(t)
	c.verdicts["acc-1/pr-1/key-1"] = Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"}
	c.verdicts["acc-2/pr-2/key-2"] = Verdict{Serve: true, AccountID: "acc-2", PrincipalID: "pr-2", KeyID: "key-2"}
	c.verdicts["acc-2/pr-1/key-4"] = Verdict{Serve: true, AccountID: "acc-2", PrincipalID: "pr-1", KeyID: "key-4"}
	c.keys["0xwallet-a"] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Products: []string{"sandbox"}, Cursor: 1,
		Verdict: &Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Cursor: 1}}
	f.br.Accounts = c
	return f, c
}

func p4SeedOrder(t *testing.T, f *usageFixture, id, sbx, acc, principal, key, address string) {
	t.Helper()
	if err := f.store.CreateOrder(context.Background(), &Order{
		ID: id, ProviderAppID: "prov-1", SandboxID: sbx, AccountID: acc, PrincipalID: principal, KeyID: key,
		KeyAddress: address,
		CPU:        2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		State: OrderOpen, CreatedAt: 1800000000, UpdatedAt: 1800000000, OpenedAt: 1800000000,
	}); err != nil {
		t.Fatal(err)
	}
}

func (c *p4FeedClient) verdictKeys() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.answered...)
}

func TestP4AKeyEventNamesTheOpenOrdersWithThatKey(t *testing.T) {
	f, c := p4Fixture(t, AccountEvent{KeyID: "key-1", Type: "key", Reason: "revoked"})
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.lookups) != 1 || c.lookups[0] != "0xwallet-a" {
		t.Fatalf("a key event looked up %v, want one lookup of the order's wallet", c.lookups)
	}
	if usable, _, ok := p1KeyState(t, f, "key-1"); !ok || usable != 1 {
		t.Fatalf("the named payer's key is usable=%d ok=%v, want 1 true", usable, ok)
	}
}

func TestP4APrincipalEventNamesOrdersAcrossAccounts(t *testing.T) {
	f, c := p4Fixture(t, AccountEvent{PrincipalID: "pr-1", Type: "principal"})
	p4SeedOrder(t, f, "ord-p2", "sbx-p2", "acc-2", "pr-1", "key-4", "")
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	for _, k := range c.verdictKeys() {
		read[k] = true
	}
	if !read["acc-1/pr-1/key-1"] || !read["acc-2/pr-1/key-4"] {
		t.Fatalf("a principal event read %v, want the open orders of both accounts", read)
	}
	if read["acc-2/pr-2/key-2"] {
		t.Fatal("a principal event read a payer of another principal")
	}
}

func TestP4AccountAndSuspensionEventsNameTheAccountsOpenOrders(t *testing.T) {
	for _, kind := range []string{"account", "suspension"} {
		f, c := p4Fixture(t, AccountEvent{AccountID: "acc-1", Type: kind})
		if err := f.br.PollFeed(context.Background()); err != nil {
			t.Fatal(err)
		}
		read := map[string]bool{}
		for _, k := range c.verdictKeys() {
			read[k] = true
		}
		if !read["acc-1/pr-1/key-1"] {
			t.Fatalf("a %s event did not read the account's open orders: %v", kind, read)
		}
		if read["acc-2/pr-2/key-2"] {
			t.Fatalf("a %s event read another account's payer", kind)
		}
	}
}

func TestP4VerdictEventsAreNarrowedByTheirPrincipalAndKey(t *testing.T) {
	f, c := p4Fixture(t,
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"},
		AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "", Type: "verdict"},
		AccountEvent{AccountID: "acc-1", Type: "verdict"},
	)
	p4SeedOrder(t, f, "ord-v9", "sbx-v9", "acc-1", "pr-1", "key-9", "")
	p4SeedOrder(t, f, "ord-v8", "sbx-v8", "acc-1", "pr-2", "key-8", "")
	c.verdicts["acc-1/pr-1/key-9"] = Verdict{Serve: true}
	c.verdicts["acc-1/pr-2/key-8"] = Verdict{Serve: true}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	for _, k := range c.verdictKeys() {
		read[k] = true
	}
	want := map[string]bool{"acc-1/pr-1/key-1": true, "acc-1/pr-1/key-9": true, "acc-1/pr-2/key-8": true}
	for k := range want {
		if !read[k] {
			t.Fatalf("a verdict event did not read %s: %v", k, read)
		}
	}
	if read["acc-2/pr-2/key-2"] {
		t.Fatal("a verdict event named another account's payer")
	}
}

func TestP4ProductAndUnknownKindsNameNobody(t *testing.T) {
	f, c := p4Fixture(t,
		AccountEvent{AccountID: "acc-1", Type: "product"},
		AccountEvent{AccountID: "acc-1", Type: "mystery"},
	)
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.lookups)+len(c.verdictKeys()) != 0 {
		t.Fatalf("unknown kinds named payers: lookups=%v verdicts=%v", c.lookups, c.verdictKeys())
	}
}

func TestP4TwoHundredEventsForOnePayerAreOneLookup(t *testing.T) {
	events := []AccountEvent{}
	for i := 0; i < 200; i++ {
		events = append(events, AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"})
	}
	f, c := p4Fixture(t, events...)
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.lookups) != 1 {
		t.Fatalf("200 events for one payer made %d lookups, want 1", len(c.lookups))
	}
	if c.verdictCalls != 0 {
		t.Fatalf("200 events for one payer asked the verdict %d times, want 0", c.verdictCalls)
	}
	if usable, _, ok := p1KeyState(t, f, "key-1"); !ok || usable != 1 {
		t.Fatalf("the payer was not read: usable=%d ok=%v", usable, ok)
	}
}

func TestP4AFailedPayerDoesNotHoldTheCursorAndIsTriedByTheNextPass(t *testing.T) {
	f, c := p4Fixture(t, AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"})
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	c.lookupFails = true
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := f.store.FeedCursor(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got == "" {
		t.Fatal("a payer that could not be read held the feed's cursor back")
	}
	if usable, _, ok := p1KeyState(t, f, "key-1"); ok && usable != 1 {
		t.Fatalf("a failed lookup made the key unusable: usable=%d", usable)
	}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(c.lookups) < 1 {
		t.Fatal("the pass did not try the payer that failed in the feed")
	}
}

func TestP4TheFeedReadsTheOpenPayersOncePerAnswer(t *testing.T) {
	events := make([]AccountEvent, 1000)
	ev := AccountEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Type: "verdict"}
	for i := range events {
		events[i] = ev
	}
	f, c := p4Fixture(t, events...)
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	before := f.store.queries.Load()
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	after := f.store.queries.Load()
	if after-before > 20 {
		t.Fatalf("one answer of 1000 events read the store %d times, want one read of the open payers", after-before)
	}
	if len(c.lookups) != 1 {
		t.Fatalf("1000 events for one payer made %d lookups, want 1 per named payer", len(c.lookups))
	}
	if calls := len(c.verdictKeys()) + len(c.lookups); calls != 1 {
		t.Fatalf("1000 events for one payer read it %d times, want once", calls)
	}
}
