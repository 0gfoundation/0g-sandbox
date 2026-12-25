package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func n2Open(t *testing.T, path string) *SQLiteStore {
	t.Helper()
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func n2Seed(t *testing.T, s *SQLiteStore, id, sbx, acc, principal, key, address string) {
	t.Helper()
	if err := s.CreateOrder(context.Background(), &Order{
		ID: id, ProviderAppID: "prov-1", SandboxID: sbx, AccountID: acc, PrincipalID: principal, KeyID: key,
		KeyAddress: address,
		CPU:        2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		State: OrderOpen, CreatedAt: 1800000000, UpdatedAt: 1800000000, OpenedAt: 1800000000,
	}); err != nil {
		t.Fatal(err)
	}
}

type n2Client struct {
	mu        sync.Mutex
	lookups   map[string]int
	fail      map[string]bool
	suspended map[string]bool
	events    []AccountEvent
	next      string
	lost      bool
}

func (c *n2Client) LookupKey(ctx context.Context, address string) (Key, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookups[address]++
	if c.fail[address] {
		return Key{}, errors.New("503 from the account service")
	}
	n := address[2:]
	k := Key{AccountID: "acc-" + n, PrincipalID: "pr-" + n, KeyID: "key-" + n, Products: []string{"sandbox"}, Cursor: 100,
		Verdict: &Verdict{AccountID: "acc-" + n, PrincipalID: "pr-" + n, KeyID: "key-" + n, PayerID: "acc-" + n, Serve: true, Cursor: 100}}
	k.Suspended = c.suspended[address]
	return k, nil
}

func (c *n2Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return Verdict{AccountID: accountID, PrincipalID: principalID, KeyID: keyID, PayerID: accountID, Serve: true, Cursor: 100}, nil
}

func (c *n2Client) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, c.Verdict, entries)
}

func (c *n2Client) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (c *n2Client) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lost {
		c.lost = false
		return nil, c.next, ErrFeedGone
	}
	ev := c.events
	c.events = nil
	return ev, c.next, nil
}

func (c *n2Client) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func (c *n2Client) count(address string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lookups[address]
}

func n2Broker(store Store, accounts AccountClient, clock *clockBox) *Broker {
	return &Broker{Store: store, AppID: "broker-1", MaxItemAge: 3600, Now: clock.Now, Accounts: accounts}
}

func n2Clock() *clockBox { return &clockBox{t: time.Unix(1800000600, 0)} }

func TestN2AnEventMarksTheKeyAndSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	store := n2Open(t, path)
	clock := n2Clock()
	accounts := &n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}}
	for i := range 30 {
		id := fmt.Sprintf("%02d", i)
		n2Seed(t, store, "ord-"+id, "sbx-"+id, "acc-"+id, "pr-"+id, "key-"+id, "0x"+id)
	}
	for i := range 30 {
		id := fmt.Sprintf("%02d", i)
		if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-" + id, PrincipalID: "pr-" + id,
			KeyID: "key-" + id, Serve: true, RefreshedAt: 1800000000 - 600 + int64(i), WrittenAt: 1800000000 - 600 + int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	lookedUp := clock.Now().Unix() - 60
	if err := store.SetKeyState(context.Background(), KeyState{KeyID: "key-29", Usable: true, BegunAt: lookedUp, WrittenAt: lookedUp, Cursor: 7}); err != nil {
		t.Fatal(err)
	}
	accounts.suspended["0x29"] = true
	accounts.fail["0x29"] = true
	accounts.events = []AccountEvent{{Type: "key", AccountID: "acc-29", KeyID: "key-29"}}
	accounts.next = "8"
	br := n2Broker(store, accounts, clock)
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	store.Close()
	reopened := n2Open(t, path)
	accounts.fail["0x29"] = false
	br = n2Broker(reopened, accounts, clock)
	for range 3 {
		if err := br.PollFeed(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
		clock.advance(time.Minute)
	}
	if n := accounts.count("0x29"); n < 2 {
		t.Fatalf("after the restart the revoked payer was read %d times, want the mark to make it read again", n)
	}
	var usable int64
	if err := reopened.db.QueryRow(`SELECT usable FROM key_states WHERE key_id='key-29'`).Scan(&usable); err != nil {
		t.Fatalf("no key state was stored for the marked payer: %v", err)
	}
	if usable != 0 {
		t.Fatalf("the revoked key is usable=%d, want 0", usable)
	}
}

func TestN2AnEventWhileTheOrderIsStillPlacingNamesItsPayer(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	accounts := &n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}}
	n2Seed(t, store, "ord-placing", "sbx-1", "acc-1", "pr-1", "key-1", "0x1")
	if _, err := store.db.Exec(`UPDATE orders SET state='placing', opened_at=0 WHERE id=?`, "ord-placing"); err != nil {
		t.Fatal(err)
	}
	accounts.events = []AccountEvent{{Type: "key", KeyID: "key-1"}}
	accounts.next = "4"
	br := n2Broker(store, accounts, n2Clock())
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := accounts.count("0x1"); n != 1 {
		t.Fatalf("an event while the order is placing read its payer %d times, want 1", n)
	}
	var usable int64
	if err := store.db.QueryRow(`SELECT usable FROM key_states WHERE key_id='key-1'`).Scan(&usable); err != nil {
		t.Fatalf("the marked payer was not read: %v", err)
	}
	if usable != 1 {
		t.Fatalf("the marked payer's key is usable=%d, want 1", usable)
	}
}

func TestN2AMarkSurvivesAnAnswerThatBeganEarlierAndIsTakenByALaterOne(t *testing.T) {
	f, _ := p1Fixture(t)
	mark := func(at int64) {
		if _, err := f.store.db.Exec(`UPDATE key_states SET marked_at=? WHERE key_id='key-1'`, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-1", Usable: true,
		BegunAt: 100, WrittenAt: 101, Cursor: 1}); err != nil {
		t.Fatal(err)
	}
	mark(50)
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-1", Usable: true,
		BegunAt: 49, WrittenAt: 60, Cursor: 6}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, marked, _ := n1Key(t, f); marked != 50 {
		t.Fatalf("a mark was taken away by an answer that began before it: marked_at=%d", marked)
	}
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-1", Usable: true,
		BegunAt: 51, WrittenAt: 60, Cursor: 7}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, marked, _ := n1Key(t, f); marked != 0 {
		t.Fatalf("a mark stayed although the stored answer began after it: marked_at=%d", marked)
	}
}

func TestN2ErrFeedGoneMakesEveryKeyNeverLookedUpAndMarksNobody(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	clock := n2Clock()
	accounts := &n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}, lost: true, next: "9"}
	now := clock.Now().Unix()
	for i := range 300 {
		id := fmt.Sprintf("%03d", i)
		n2Seed(t, store, "ord-"+id, "sbx-"+id, "acc-"+id, "pr-"+id, "key-"+id, "0x"+id)
		accounts.fail["0x"+id] = true
		if err := store.SetKeyState(context.Background(), KeyState{KeyID: "key-" + id, Usable: true,
			BegunAt: now - 600, WrittenAt: now - 600, Cursor: 3}); err != nil {
			t.Fatal(err)
		}
	}
	br := n2Broker(store, accounts, clock)
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if place, err := store.FeedCursor(context.Background()); err != nil || place != "9" {
		t.Fatalf("the feed continues from %q (%v), want the head 9", place, err)
	}
	var old, marked int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM key_states WHERE refreshed_at!=0`).Scan(&old); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM key_states WHERE marked_at!=0`).Scan(&marked); err != nil {
		t.Fatal(err)
	}
	if old != 0 || marked != 0 {
		t.Fatalf("after the place was lost %d keys still count as looked up and %d are marked, want 0 and 0", old, marked)
	}
}

func TestN2ManyEventsAreOneReadOneTransactionOneLookupEach(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	accounts := &n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}}
	for i := range 1000 {
		id := fmt.Sprintf("%04d", i)
		n2Seed(t, store, "ord-"+id, "sbx-"+id, "acc-"+id, "pr-"+id, "key-"+id, "0x"+id)
		accounts.fail["0x"+id] = true
		accounts.events = append(accounts.events, AccountEvent{Type: "key", KeyID: "key-" + id})
	}
	accounts.next = "1"
	br := n2Broker(store, accounts, n2Clock())
	store.QueryCountReset()
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	looked := 0
	for i := range 1000 {
		looked += accounts.count(fmt.Sprintf("0x%04d", i))
	}
	if looked != 1000 {
		t.Fatalf("%d lookups for the events of a thousand orders, want one each", looked)
	}
	if got := store.QueryCount(); got < 1001 || got > 1004 {
		t.Fatalf("the feed turn took %d statements, want one read of the payers, one mark each and the cursor", got)
	}
}

func TestN2AFailingFeedMoveKeepsThePlace(t *testing.T) {
	f := newUsageFixture(t)
	if _, ok := any(f.store).(failsFeedMove); !ok {
		t.Fatal("the feed has no single store call that moves the place and marks together")
	}
	accounts := &n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}}
	accounts.events = []AccountEvent{{Type: "key", KeyID: "key-1"}}
	accounts.next = "4"
	f.br.Accounts = accounts
	f.br.Store = brokenFeedMove{Store: f.store, broken: true}
	if err := f.br.PollFeed(context.Background()); err == nil {
		t.Fatal("a feed turn whose transaction failed was told as fine")
	}
	if place, err := f.store.FeedCursor(context.Background()); err != nil || place != "" {
		t.Fatalf("the place moved to %q (%v) although the transaction failed", place, err)
	}
	var marked int64
	if err := f.store.db.QueryRow(`SELECT marked_at FROM key_states WHERE key_id='key-1'`).Scan(&marked); err == nil && marked != 0 {
		t.Fatalf("a key was marked although the transaction failed: %d", marked)
	}
	f.br.Store = brokenFeedMove{Store: f.store}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if place, err := f.store.FeedCursor(context.Background()); err != nil || place != "4" {
		t.Fatalf("the place is %q (%v), want 4 after the store came back", place, err)
	}
}

type failsFeedMove interface {
	MoveFeedCursor(ctx context.Context, place, next string, at int64, lost bool, events []AccountEvent) ([]payer, error)
}

type brokenFeedMove struct {
	Store
	broken bool
}

func (s brokenFeedMove) MoveFeedCursor(ctx context.Context, place, next string, at int64, lost bool, events []AccountEvent) ([]payer, error) {
	if s.broken {
		return nil, errors.New("database is locked")
	}
	return s.Store.(failsFeedMove).MoveFeedCursor(ctx, place, next, at, lost, events)
}
