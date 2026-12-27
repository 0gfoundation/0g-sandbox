package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type n3Client struct {
	mu            sync.Mutex
	lookups       map[string]int
	verdictCalls  atomic.Int64
	inFlight      atomic.Int64
	maxInFlight   int64
	maxCall       int64
	calls         []int
	verdictFn     func(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error)
	singleVerdict func(ctx context.Context) (Verdict, error)
	lookupKeyOut  func(address string) (Key, error)
}

func (c *n3Client) LookupKey(ctx context.Context, address string) (Key, error) {
	c.mu.Lock()
	c.lookups[address]++
	out := c.lookupKeyOut
	c.mu.Unlock()
	return out(address)
}

func (c *n3Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	c.mu.Lock()
	fn := c.singleVerdict
	c.mu.Unlock()
	return fn(ctx)
}

func (c *n3Client) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	c.mu.Lock()
	c.calls = append(c.calls, len(entries))
	c.verdictCalls.Add(1)
	if int64(len(entries)) > c.maxCall {
		c.maxCall = int64(len(entries))
	}
	n := c.inFlight.Load()
	if n > c.maxInFlight {
		c.maxInFlight = n
	}
	fn := c.verdictFn
	c.mu.Unlock()
	return fn(ctx, entries)
}

func (c *n3Client) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (c *n3Client) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, cursor, nil
}

func (c *n3Client) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func n3GoodKey(address string) Key {
	n := address[2:]
	return Key{AccountID: "acc-" + n, PrincipalID: "pr-" + n, KeyID: "key-" + n, Products: []string{"sandbox"}, Cursor: 100}
}

func n3Answers(entries []VerdictEntry) []VerdictAnswer {
	out := make([]VerdictAnswer, len(entries))
	for i, e := range entries {
		out[i] = VerdictAnswer{Verdict: Verdict{AccountID: e.AccountID, PrincipalID: e.PrincipalID, KeyID: e.KeyID,
			PayerID: e.AccountID, Serve: true, Cursor: 100}}
	}
	return out
}

func n3SeedPayers(t *testing.T, store *SQLiteStore, n int, refreshedAt int64) {
	t.Helper()
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		id := fmt.Sprintf("%05d", i)
		if _, err := tx.Exec(`INSERT INTO orders(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,key_address,
			cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
			VALUES (?,?,?,?,?,?,?,2,4,10,100,100,100,'open',1800000000,1800000000,1800000000)`,
			"ord-"+id, "prov-1", "sbx-"+id, "acc-"+id, "pr-"+id, "key-"+id, "0x"+id); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO triple_verdicts(account_id,principal_id,key_id,serve,reason,payer_id,scopes,refreshed_at,written_at,cursor)
			VALUES (?,?,?,1,'','', '[]',?, ?,100)`, "acc-"+id, "pr-"+id, "key-"+id, refreshedAt, refreshedAt); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO key_states(key_id,usable,expires_at,refreshed_at,written_at,cursor,marked_at)
			VALUES (?,1,0,?,?,100,0)`, "key-"+id, refreshedAt, refreshedAt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func n3ClientFor(call time.Duration) *n3Client {
	return &n3Client{
		lookups: map[string]int{},
		verdictFn: func(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
			time.Sleep(call)
			return n3Answers(entries), nil
		},
		singleVerdict: func(ctx context.Context) (Verdict, error) {
			return Verdict{Serve: true, Cursor: 100}, nil
		},
		lookupKeyOut: func(address string) (Key, error) { return n3GoodKey(address), nil },
	}
}

func TestN3OnePassRenewsTenThousandVerdicts(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	now := int64(1800000600)
	n3SeedPayers(t, store, 10000, now-840)
	clock := &clockBox{t: time.Unix(now, 0)}
	c := n3ClientFor(5 * time.Millisecond)
	br := n2Broker(store, c, clock)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second*raceSlowdown)
	defer cancel()
	done := make(chan bool)
	go func() {
		if err := br.RefreshOpenOrderTriples(ctx); err != nil {
			t.Error(err)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(19 * time.Second * raceSlowdown):
		t.Fatal("the pass did not end with its context")
	}
	var oldest int64
	if err := store.db.QueryRow(`SELECT MIN(refreshed_at) FROM triple_verdicts`).Scan(&oldest); err != nil {
		t.Fatal(err)
	}
	if oldest < now {
		t.Fatalf("after one pass the oldest verdict is still %d, want every one renewed at %d", oldest, now)
	}
	c.mu.Lock()
	maxTogether, maxEntries, calls := c.maxInFlight, c.maxCall, c.verdictCalls.Load()
	c.mu.Unlock()
	if maxTogether > 4 {
		t.Fatalf("%d verdict calls at once, want at most 4", maxTogether)
	}
	if maxEntries > 100 {
		t.Fatalf("a verdict call carried %d entries, want at most 100", maxEntries)
	}
	if calls < 100 || calls > 130 {
		t.Fatalf("%d verdict calls for ten thousand payers, want about a hundred", calls)
	}
}

type bulkVerdictStore interface {
	SetTripleVerdicts(ctx context.Context, tvs []TripleVerdict) error
}

type verdictCountingStore struct {
	Store
	bulkCalls atomic.Int64
}

func (s *verdictCountingStore) SetTripleVerdicts(ctx context.Context, tvs []TripleVerdict) error {
	s.bulkCalls.Add(1)
	return s.Store.(bulkVerdictStore).SetTripleVerdicts(ctx, tvs)
}

func TestN3TheAnswersOfACallAreStoredInOneTransaction(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	if _, ok := any(store).(bulkVerdictStore); !ok {
		t.Fatal("the store has no one way to store the answers of a whole call together")
	}
	now := int64(1800000600)
	n3SeedPayers(t, store, 250, now-840)
	clock := &clockBox{t: time.Unix(now, 0)}
	c := n3ClientFor(time.Millisecond)
	s := &verdictCountingStore{Store: store}
	br := n2Broker(s, c, clock)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := br.RefreshOpenOrderTriples(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.bulkCalls.Load(); got != 3 {
		t.Fatalf("the answers of three calls were stored in %d transactions, want one each", got)
	}
}

func TestN3ARefusedCallIsAskedAgainInHalvesAndAnEntryErrorLeavesTheStored(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	if _, ok := any(store).(bulkVerdictStore); !ok {
		t.Fatal("the store has no one way to store the answers of a whole call together")
	}
	now := int64(1800000600)
	n3SeedPayers(t, store, 250, now-840)
	bad := "acc-00004"
	clock := &clockBox{t: time.Unix(now, 0)}
	c := n3ClientFor(0)
	c.singleVerdict = func(ctx context.Context) (Verdict, error) {
		return Verdict{}, errors.New("connection refused")
	}
	c.verdictFn = func(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
		hasBad := false
		for _, e := range entries {
			if e.AccountID == bad {
				hasBad = true
			}
		}
		if hasBad {
			if len(entries) == 1 {
				return []VerdictAnswer{{Err: errors.New("not_found")}}, nil
			}
			return nil, ErrRefused
		}
		return n3Answers(entries), nil
	}
	br := n2Broker(store, c, clock)
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	var oldCount, renewed int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM triple_verdicts WHERE refreshed_at=?`, now-840).Scan(&oldCount); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM triple_verdicts WHERE refreshed_at=?`, now).Scan(&renewed); err != nil {
		t.Fatal(err)
	}
	if oldCount != 1 || renewed != 249 {
		t.Fatalf("after the pass %d verdicts are old and %d renewed, want the refused one old and 249 renewed", oldCount, renewed)
	}
	c.mu.Lock()
	sizes := c.calls
	c.mu.Unlock()
	single, halved := false, false
	for _, n := range sizes {
		if n == 1 {
			single = true
		}
		for _, m := range sizes {
			if n == 2*m {
				halved = true
			}
		}
	}
	if !single || !halved {
		t.Fatalf("the refused call was not asked again in halves: %v", sizes)
	}
}

func TestN3AHangingServiceEndsThePassWithItsContextAndNobodyIsLost(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	now := int64(1800000600)
	n3SeedPayers(t, store, 20, now-1200)
	clock := &clockBox{t: time.Unix(now, 0)}
	c := n3ClientFor(0)
	c.lookupKeyOut = func(address string) (Key, error) {
		return n3GoodKey(address), nil
	}
	c.verdictFn = func(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c.singleVerdict = func(ctx context.Context) (Verdict, error) {
		<-ctx.Done()
		return Verdict{}, ctx.Err()
	}
	br := n2Broker(store, c, clock)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	done := make(chan bool)
	start := time.Now()
	go func() {
		br.RefreshOpenOrderTriples(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(7 * time.Second):
		t.Fatal("the pass did not end with its context")
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Fatalf("the pass took %v, want it to end with its context", took)
	}
	if calls := c.verdictCalls.Load(); calls == 0 {
		t.Fatal("the pass never asked the verdicts of the hanging service")
	}
	var oldest int64
	if err := store.db.QueryRow(`SELECT MIN(refreshed_at) FROM triple_verdicts`).Scan(&oldest); err != nil {
		t.Fatal(err)
	}
	if oldest != now-1200 {
		t.Fatalf("a hanging service made the pass lose what was stored: oldest verdict %d, want %d", oldest, now-1200)
	}
}

func TestN3NoBackoffForVerdictsAfterAnOutage(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	now := int64(1800000600)
	n3SeedPayers(t, store, 20, now-1200)
	clock := &clockBox{t: time.Unix(now, 0)}
	c := n3ClientFor(0)
	c.verdictFn = func(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
		return nil, errors.New("connection refused")
	}
	c.singleVerdict = func(ctx context.Context) (Verdict, error) {
		return Verdict{}, errors.New("connection refused")
	}
	br := n2Broker(store, c, clock)
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.verdictFn = func(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
		return n3Answers(entries), nil
	}
	c.singleVerdict = func(ctx context.Context) (Verdict, error) {
		return Verdict{Serve: true, Cursor: 100}, nil
	}
	c.verdictCalls.Store(0)
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.verdictCalls.Load(); got != 1 {
		t.Fatalf("the first pass after the outage asked %d verdict calls, want all twenty payers in one", got)
	}
	var renewed int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM triple_verdicts WHERE refreshed_at=?`, now).Scan(&renewed); err != nil {
		t.Fatal(err)
	}
	if renewed != 20 {
		t.Fatalf("the first pass after the outage renewed %d of 20 payers", renewed)
	}
}
