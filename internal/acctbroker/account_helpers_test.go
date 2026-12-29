package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
	"net/http"
	"sync/atomic"
)

type r5RecordingAccount struct {
	calls chan [3]string
	cut   bool
}

type r4FeedClient struct {
	mu           chanMutex
	events       []AccountEvent
	keys         map[string]Key
	verdicts     map[string]Verdict
	feedCursors  atomic.Int64
	verdictCalls atomic.Int64
	failVerdict  atomic.Int64
}

func r4P3Report(t *testing.T, b *Broker, windowStart int64) ItemAnswer {
	t.Helper()
	body := map[string]any{
		"window_start": windowStart,
		"window_end":   windowStart + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(body)
	code, _, answers, _, err := b.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	a, ok := answers["sbx-1"]
	if !ok {
		t.Fatal("no answer for sbx-1")
	}
	return a
}

type r5HangingGateway struct {
	entries atomic.Int64
	release chan struct{}
	once    sync.Once
}

func d1SuspendThenMark(t *testing.T, f *userFixture) *Order {
	t.Helper()
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	k := f.accounts.keys[f.addr]
	k.Suspended = true
	f.accounts.keys[f.addr] = k
	sCode, _ := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if sCode != http.StatusForbidden {
		t.Fatalf("a suspended key must be refused: %d", sCode)
	}
	unusable, err := f.store.KeyUnusable(context.Background(), f.addr, 1800000000)
	if err != nil {
		t.Fatal(err)
	}
	if !unusable {
		t.Fatal("a refused key must carry the unusable mark")
	}
	k.Suspended = false
	f.accounts.keys[f.addr] = k
	return &orders[0]
}

type r7bVerdictAccount struct {
	failKeys map[string]bool
}

func (a *r5RecordingAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

type r5FeedClient struct {
	mu           sync.Mutex
	events       []AccountEvent
	keyFails     atomic.Bool
	verdictCalls atomic.Int64
	verdicts     map[string]Verdict
	keys         map[string]Key
}

func ar4Get(t *testing.T, f *userFixture) (int, map[string]any) {
	t.Helper()
	code, body := f.call(t, http.MethodGet, "/v1/account", nil, nil)
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	return code, parsed
}

type l1Accounts struct {
	maxItemAge int64
	now        func() time.Time
	hang       map[string]bool
	fail       map[string]bool
	drop       map[string]bool
	unknown    map[string]bool
	reject     map[string]bool
	applied    map[string]bool
	mu         sync.Mutex
	perCall    [][]UsageItemReport
}

func (g *r5HangingGateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	g.entries.Add(1)
	<-g.release
	return http.StatusServiceUnavailable, []byte(`{}`), nil
}

func (a *r7bVerdictAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

type m1End string

const (
	m1Answers m1End = "answers"
	m1Hangs   m1End = "hangs"
	m1Fails   m1End = "fails"
	// Answers, but the first item of the account's tenth minute never gets an outcome.
	m1Leaves m1End = "leaves one out"
)

type chanMutex struct{}

func (c *r4FeedClient) LookupKey(ctx context.Context, address string) (Key, error) {
	if k, ok := c.keys[address]; ok {
		return k, nil
	}
	return Key{}, ErrKeyUnknown
}

func (c *r5FeedClient) LookupKey(ctx context.Context, address string) (Key, error) {
	if c.keyFails.Load() {
		return Key{}, errors.New("key lookup down")
	}
	if k, ok := c.keys[address]; ok {
		return k, nil
	}
	return Key{AccountID: address, KeyID: address, Products: []string{"sandbox"}}, nil
}

func ar4OpenOrder(id, provider, sbx string) *Order {
	at := int64(1800000000 - 7200)
	return &Order{ID: id, ProviderAppID: provider, SandboxID: sbx, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		State: OrderOpen, CreatedAt: at, UpdatedAt: at, OpenedAt: at}
}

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

type m1Account struct {
	id        string
	sandboxes int
	from      int
	call      func(minute, items int) (time.Duration, m1End)
	// When set, one of these minutes makes the whole call that carries it end like this.
	spoilt   []int
	spoiltBy m1End
}

func (a *r7bVerdictAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (a *l1Accounts) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}

func (a *r5RecordingAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (a *r7bVerdictAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

type ar4Gateway struct {
	mu    sync.Mutex
	calls map[string]int
	lists map[string]string
}

func r4P3Fixture(t *testing.T) (*usageFixture, int64) {
	t.Helper()
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	f.br.Accounts = &stubAccount{
		verdicts: map[string]Verdict{
			"acc-1/pr-1/key-1": {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}},
		},
	}
	return f, now
}

func (c *r5FeedClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (a *r7bVerdictAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func (a *r5RecordingAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func errR4AccountDown() error {
	return &r4AccountDownError{}
}

// The account service with a clock: it refuses what is older than an hour and notices when it is called too often at once.
type m1Service struct {
	start    time.Time
	accounts map[string]*m1Account
	mu       sync.Mutex
	known    map[string]bool
	charged  map[string]int
	hourly   map[string]map[int]int
	lost     map[string]int
	refused  map[string]int
	calls    map[string]int
	busy     map[string]bool
	atOnce   int
	mostOnce int
	twice    bool
	waiting  map[string]int
}

func (c *r5FeedClient) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	start := 0
	if cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err == nil {
			start = n + 1
		}
	}
	if start >= len(c.events) {
		return nil, cursor, nil
	}
	out := []AccountEvent{}
	for i := start; i < len(c.events); i++ {
		out = append(out, c.events[i])
	}
	return out, strconv.Itoa(len(c.events) - 1), nil
}

func (g *ar4Gateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.calls == nil {
		g.calls = map[string]int{}
	}
	g.calls[l.AppID]++
	if method == http.MethodGet && pathAndQuery == "/api/sandbox" {
		if answer, ok := g.lists[l.AppID]; ok && answer != "down" {
			return http.StatusOK, []byte(answer), nil
		}
		return 0, nil, context.DeadlineExceeded
	}
	return http.StatusOK, []byte(`{}`), nil
}

func (a *r5RecordingAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func (a *l1Accounts) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

type r4AccountDownError struct{}

func d1UsageVerdict(t *testing.T, f *userFixture, order *Order, at time.Time) string {
	t.Helper()
	body := map[string]any{
		"window_start": at.Unix() - 60,
		"window_end":   at.Unix(),
		"items": []map[string]any{{"sandbox_id": order.SandboxID, "order_id": order.ID, "account_id": order.AccountID,
			"cpu": order.CPU, "mem_gb": order.MemGB, "disk_gb": order.DiskGB, "run_secs": 45, "present": true, "closed": false}},
	}
	raw, _ := json.Marshal(body)
	code, _, answers, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusOK {
		t.Fatalf("usage report: %d", code)
	}
	a, ok := answers[order.SandboxID]
	if !ok {
		t.Fatalf("the report was not answered for %s: %+v", order.SandboxID, answers)
	}
	return a.Verdict
}

func (*r4AccountDownError) Error() string { return "account down" }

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

func (a *l1Accounts) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func (c *r4FeedClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}

func (a *l1Accounts) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	account := ""
	if len(items) > 0 {
		account = items[0].AccountID
	}
	a.mu.Lock()
	a.perCall = append(a.perCall, items)
	hang := a.hang[account]
	fail := a.fail[account]
	a.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	if fail {
		return nil, nil, fmt.Errorf("l1: injected report failure")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	outcomes := make([]ItemOutcome, 0, len(items))
	verdicts := map[UsageItemReport]bool{}
	for _, it := range items {
		verdicts[it] = true
		now := a.now().Unix()
		switch {
		case a.drop[it.EventID]:
			continue
		case a.unknown[it.EventID]:
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "deferred"})
		case a.reject[it.EventID]:
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: "policy"})
		case a.maxItemAge > 0 && it.WindowStart < now-a.maxItemAge:
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: "too_old"})
		case a.applied[it.EventID]:
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "duplicate", Reason: "seen"})
		default:
			a.applied[it.EventID] = true
			outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
		}
	}
	outs := []Verdict{}
	for it := range verdicts {
		left := int64(1)
		outs = append(outs, Verdict{Serve: true, PrincipalID: it.PrincipalID, KeyID: it.KeyID,
			Scopes: []Scope{{Kind: "account", ID: it.AccountID, LeftMicros: &left}}})
	}
	return outcomes, outs, nil
}

func (c *r4FeedClient) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	if cursor != "" {
		c.feedCursors.Add(1)
	}
	start := 0
	if cursor == "0" {
		start = 1
	} else if cursor == "1" {
		start = 2
	}
	out := []AccountEvent{}
	for i := start; i < len(c.events); i++ {
		out = append(out, c.events[i])
	}
	if len(out) == 0 {
		return nil, cursor, nil
	}
	return out, strconv.Itoa(start + len(out) - 1), nil
}

func m1NewService(accounts ...*m1Account) *m1Service {
	s := &m1Service{start: time.Now(), accounts: map[string]*m1Account{}, known: map[string]bool{}, charged: map[string]int{}, hourly: map[string]map[int]int{},
		lost: map[string]int{}, refused: map[string]int{}, calls: map[string]int{}, busy: map[string]bool{}, waiting: map[string]int{}}
	for _, a := range accounts {
		s.accounts[a.id] = a
	}
	return s
}

func (c *r5FeedClient) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func r5FeedFixture(t *testing.T, events ...AccountEvent) (*usageFixture, *r5FeedClient) {
	t.Helper()
	f := newUsageFixture(t)
	client := &r5FeedClient{
		events: events,
		keys:   map[string]Key{},
		verdicts: map[string]Verdict{
			"acc-1/pr-1/key-1": {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}},
		},
	}
	f.br.Accounts = client
	return f, client
}

func (s *m1Service) LookupKey(context.Context, string) (Key, error) { return Key{}, ErrKeyUnknown }

func (s *m1Service) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (c *r4FeedClient) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}

func (s *m1Service) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func r4P5Fixture(t *testing.T, events ...AccountEvent) (*usageFixture, *r4FeedClient) {
	t.Helper()
	f := newUsageFixture(t)
	client := &r4FeedClient{
		events: events,
		keys: map[string]Key{
			"key-1": {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Products: []string{"sandbox"}},
		},
		verdicts: map[string]Verdict{
			"acc-1/pr-1/key-1": {Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}},
		},
	}
	f.br.Accounts = client
	return f, client
}

func (s *m1Service) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	account := items[0].AccountID
	s.mu.Lock()
	takes, end := s.accounts[account].call(int(time.Since(s.start)/time.Minute), len(items))
	for _, bad := range s.accounts[account].spoilt {
		for _, it := range items {
			if it.WindowStart == s.start.Unix()+int64(bad)*60 {
				end = s.accounts[account].spoiltBy
			}
		}
	}
	s.calls[account]++
	s.atOnce++
	s.mostOnce = max(s.mostOnce, s.atOnce)
	s.twice = s.twice || s.busy[account]
	s.busy[account] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.atOnce--
		s.busy[account] = false
		s.mu.Unlock()
	}()
	if end == m1Hangs {
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	select {
	case <-time.After(takes):
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	if end == m1Fails {
		return nil, nil, errors.New("502")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	outcomes := []ItemOutcome{}
	for i, it := range items {
		if it.AccountID != account {
			return nil, nil, errors.New("one call, two accounts")
		}
		outcome := "applied"
		switch {
		case s.known[it.EventID]:
			outcome = "duplicate"
		case it.WindowEnd < time.Now().Unix()-3600:
			outcome = "rejected"
			s.refused[account]++
		default:
			s.known[it.EventID] = true
			s.charged[account]++
			if s.hourly[account] == nil {
				s.hourly[account] = map[int]int{}
			}
			s.hourly[account][int(it.WindowStart-s.start.Unix())/3600]++
		}
		if end == m1Leaves && it.WindowStart == s.start.Unix()+600 && i%3 == 0 {
			continue
		}
		outcomes = append(outcomes, ItemOutcome{EventID: it.EventID, Outcome: outcome})
	}
	return outcomes, nil, nil
}

func (a *l1Accounts) callEventCount() map[string]int {
	out := map[string]int{}
	for _, call := range a.calls() {
		for _, it := range call {
			out[it.EventID]++
		}
	}
	return out
}

type r4HangingAccounts struct {
	inner AccountClient
	calls atomic.Int64
}

func (h *r4HangingAccounts) LookupKey(ctx context.Context, address string) (Key, error) {
	h.calls.Add(1)
	return h.inner.LookupKey(ctx, address)
}

func (h *r4HangingAccounts) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	h.calls.Add(1)
	return nil, nil, nil
}

func (h *r4HangingAccounts) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return h.inner.Feed(ctx, cursor)
}

func (a *l1Alerter) Notify(_ context.Context, kind alert.Kind, sev alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, alert.Entry{Kind: kind, Severity: sev, Message: message, Details: details})
}

func m1AddMinute(t *testing.T, store *SQLiteStore, minute int, start int64, accounts []*m1Account) {
	t.Helper()
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ws := start + int64(minute)*60
	for _, a := range accounts {
		if minute < a.from {
			continue
		}
		for i := 0; i < a.sandboxes; i++ {
			sandbox := fmt.Sprintf("%s-%d", a.id, i)
			items := []AccountItem{}
			for _, sku := range []string{"cpu", "mem", "disk"} {
				items = append(items, AccountItem{EventID: eventID("prov-1", sandbox, sku, ws), WindowStart: ws, WindowEnd: ws + 60,
					AccountID: a.id, PrincipalID: "pr", KeyID: "key", SKU: sku, AmountMicros: 5, ProviderMicros: 5, ProviderID: "prov-1", Resource: sandbox})
			}
			raw, err := json.Marshal(items)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(`INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,items_json,created_at)
				VALUES ('prov-1',?,?,?,?,?)`, sandbox, ws, a.id, raw, ws); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func (h *r4HangingAccounts) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return h.inner.ReclaimCheck(ctx, accountID)
}

// m1Run lives through the minutes as cmd/acctbroker does: a minute of usage, then a pass of at most 50 seconds.
func m1Run(t *testing.T, minutes, atOnce int, accounts []*m1Account) *m1Service {
	t.Helper()
	return m1RunWith(t, minutes, atOnce, 200, accounts)
}

// handleAccountEvents marks the payers the events name, then reads them, as a feed turn does for its
// events when the place does not move.
func (b *Broker) handleAccountEvents(ctx context.Context, events []AccountEvent) error {
	named, err := b.Store.MoveFeedCursor(ctx, "", "", b.Now().Unix(), false, events)
	if err != nil {
		return err
	}
	b.readPayers(ctx, named, func(p payer, err error) {
		if err != nil {
			zap.L().Warn("an event's payer could not be read", zap.String("key", p.key), zap.Error(err))
		}
	})
	return nil
}
