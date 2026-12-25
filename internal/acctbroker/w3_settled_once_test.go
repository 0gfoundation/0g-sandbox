package acctbroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func w3SentCount(client *m2Accounts, eventID string) int {
	client.mu.Lock()
	defer client.mu.Unlock()
	n := 0
	for _, call := range client.calls {
		for _, it := range call {
			if it.EventID == eventID {
				n++
			}
		}
	}
	return n
}

func w3Row(t *testing.T, f *usageFixture, ws int64) (sentAt, neverResend int64, items []AccountItem) {
	t.Helper()
	var itemsJSON []byte
	if err := f.store.db.QueryRow(`SELECT sent_at, never_resend, items_json FROM account_outbox
		WHERE provider_app_id='prov-1' AND sandbox_id='sbx-1' AND window_start=?`, ws).Scan(&sentAt, &neverResend, &itemsJSON); err != nil {
		t.Fatal(err)
	}
	if len(itemsJSON) > 0 && string(itemsJSON) != "[]" && string(itemsJSON) != "null" {
		if err := json.Unmarshal(itemsJSON, &items); err != nil {
			t.Fatal(err)
		}
	}
	return sentAt, neverResend, items
}

func w3Spend(t *testing.T, f *usageFixture, account string) int64 {
	t.Helper()
	spend, err := f.store.AccountSpendSince(context.Background(), account, "1970-01-01")
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, v := range spend {
		total += v
	}
	return total
}

func TestW3APartlyRefusedMinuteIsNotSentAgain(t *testing.T) {
	f, client, rec := newWaitingFixture(t)
	now := f.br.Now().Unix()
	ws := now - 120
	items := m2Report(t, f.br, ws, 60)
	bySKU := m2ItemsBySKU(items)
	client.ForceRefusal(bySKU["cpu"].EventID, "over_provider")
	client.ForceRefusal(bySKU["disk"].EventID, "unknown_sku")
	for range 4 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if sent, never, kept := w3Row(t, f, ws); sent != 0 || never != 0 || len(kept) != 1 || kept[0].SKU != "disk" {
		t.Fatalf("the row keeps only what waits: sent=%d never=%d items=%+v", sent, never, kept)
	}
	for _, sku := range []string{"cpu", "mem"} {
		if n := w3SentCount(client, bySKU[sku].EventID); n != 1 {
			t.Fatalf("the %s item was sent %d times in four passes, want once", sku, n)
		}
	}
	if n := len(rec.ofKind("acct_item_rejected")); n != 1 {
		t.Fatalf("four passes raised %d refused alerts, want one", n)
	}
	var refusedRaw []byte
	if err := f.store.db.QueryRow(`SELECT refused_items FROM usage_windows
		WHERE provider_app_id='prov-1' AND sandbox_id='sbx-1' AND window_start=?`, ws).Scan(&refusedRaw); err != nil {
		t.Fatal(err)
	}
	var refused []string
	if err := json.Unmarshal(refusedRaw, &refused); err != nil {
		t.Fatal(err)
	}
	if len(refused) != 1 || refused[0] != bySKU["cpu"].EventID {
		t.Fatalf("the refused item is kept as %+v", refused)
	}
	if want := m2Total(items) - bySKU["cpu"].AmountMicros; w3Spend(t, f, "acc-1") != want {
		t.Fatalf("the spend holds %d, want the refused item off and the waiting one still counted: %d", w3Spend(t, f, "acc-1"), want)
	}
	client.ClearRefusal(bySKU["disk"].EventID)
	f.br.Now = func() time.Time { return time.Unix(now+700, 0) }
	for range 3 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if sent, _, _ := w3Row(t, f, ws); sent == 0 {
		t.Fatalf("after the price is there the minute is not settled: sent=%d", sent)
	}
	f.br.Now = func() time.Time { return time.Unix(now+700, 0) }
	m2Report(t, f.br, ws+60, 0)
	f.br.Now = func() time.Time { return time.Unix(now+32*86400, 0) }
	if err := f.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	var minutes, micros int64
	if err := f.store.db.QueryRow(`SELECT minutes, account_micros FROM usage_days`).Scan(&minutes, &micros); err != nil {
		t.Fatal(err)
	}
	want := m2Total(items) - bySKU["cpu"].AmountMicros
	if minutes != 1 || micros != want {
		t.Fatalf("the day holds minutes=%d micros=%d, want 1 and %d", minutes, micros, want)
	}
}

func TestW3TheLaterMinutesOfAnAccountGoBeforeAWaitingOne(t *testing.T) {
	f, client, _ := newWaitingFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	f.br.MaxItemAge = 7 * 86400
	first := clock.Now().Unix() - 120
	itemsOne := m2Report(t, f.br, first, 60)
	client.ForceRefusal(m2ItemsBySKU(itemsOne)["disk"].EventID, "unknown_sku")
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	second := clock.Now().Unix() - 60
	itemsTwo := m2Report(t, f.br, second, 60)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, _, kept := w3Row(t, f, first); len(kept) != 1 || kept[0].SKU != "disk" {
		t.Fatalf("the first minute keeps only its waiting item: %+v", kept)
	}
	if sentAt, _, _ := w3Row(t, f, second); sentAt == 0 {
		t.Fatal("a minute that waits held up the later minute of its account")
	}
	for _, sku := range []string{"cpu", "mem", "disk"} {
		if n := w3SentCount(client, m2ItemsBySKU(itemsTwo)[sku].EventID); n != 1 {
			t.Fatalf("the later minute's %s item was sent %d times", sku, n)
		}
	}
	if n := w3SentCount(client, m2ItemsBySKU(itemsOne)["cpu"].EventID); n != 1 {
		t.Fatalf("the minute that waits took its cpu along %d times, want once", n)
	}
	client.ClearRefusal(m2ItemsBySKU(itemsOne)["disk"].EventID)
	clock.advance(10 * time.Minute)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if sentAt, _, _ := w3Row(t, f, first); sentAt == 0 {
		t.Fatal("after its ten minutes the waiting minute does not go out")
	}
}

func TestW3EveryMinuteIsChargedWhileOthersWait(t *testing.T) {
	f, _, _ := newWaitingFixture(t)
	client := &w3CuttingClient{inner: newM2Accounts(100000000)}
	f.br.Accounts = client
	f.br.MaxItemAge = 7 * 86400
	f.br.ReportItemsPerCall = 600
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	const minutes = 360
	pass := func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client.arm(cancel, 1)
		f.br.DrainOutbox(ctx, 1000)
	}
	for m := range minutes {
		clock.mu.Lock()
		clock.t = time.Unix(1800000000, 0).Add(time.Duration(m) * time.Minute)
		clock.mu.Unlock()
		w3FreshVerdict(t, f, clock)
		m2Report(t, f.br, clock.Now().Unix()-60, 60)
		pass()
	}
	for range 240 {
		clock.mu.Lock()
		clock.t = clock.t.Add(10 * time.Minute)
		clock.mu.Unlock()
		if accounts, err := f.store.PendingOutboxAccounts(context.Background(), 0, clock.Now().Unix()); err != nil {
			t.Fatal(err)
		} else if len(accounts) == 0 {
			break
		}
		w3FreshVerdict(t, f, clock)
		pass()
	}
	for _, sku := range []string{"cpu", "mem"} {
		if n := client.appliedCount(sku); n != minutes {
			t.Fatalf("%s was applied for %d of %d minutes", sku, n, minutes)
		}
	}
}

func w3FreshVerdict(t *testing.T, f *usageFixture, clock *clockBox) {
	t.Helper()
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1"}}, RefreshedAt: clock.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
}

type w3CuttingClient struct {
	inner *m2Accounts
	mu    sync.Mutex
	cut   context.CancelFunc
	calls int64
	trace func(format string, args ...any)
}

func (c *w3CuttingClient) arm(cut context.CancelFunc, calls int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cut, c.calls = cut, calls
}

func (c *w3CuttingClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	c.mu.Lock()
	c.calls--
	n := c.calls
	cut := c.cut
	c.mu.Unlock()
	var taken []UsageItemReport
	for _, it := range items {
		if it.SKU != "disk" {
			taken = append(taken, it)
		}
	}
	kept, _, err := c.inner.ReportUsage(ctx, taken)
	if err != nil {
		return nil, nil, err
	}
	byID := map[string]ItemOutcome{}
	for _, oc := range kept {
		byID[oc.EventID] = oc
	}
	out := []ItemOutcome{}
	for _, it := range items {
		if it.SKU == "disk" {
			out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "rejected", Reason: "unknown_sku"})
			continue
		}
		out = append(out, byID[it.EventID])
	}
	if c.trace != nil {
		c.trace("call of %d items, window %d", len(items), items[0].WindowStart)
	}
	if n == 0 && cut != nil {
		cut()
	}
	return out, nil, nil
}

func (c *w3CuttingClient) LookupKey(context.Context, string) (Key, error) {
	return Key{}, ErrKeyUnknown
}
func (c *w3CuttingClient) Verdict(_ context.Context, acc, pr, key string) (Verdict, error) {
	return Verdict{AccountID: acc, PrincipalID: pr, KeyID: key, Serve: true,
		Scopes: []Scope{{Kind: "account", ID: acc}}}, nil
}
func (c *w3CuttingClient) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, c.Verdict, entries)
}
func (c *w3CuttingClient) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}
func (c *w3CuttingClient) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func (c *w3CuttingClient) appliedCount(sku string) int {
	c.inner.mu.Lock()
	defer c.inner.mu.Unlock()
	distinct := map[string]bool{}
	for _, call := range c.inner.calls {
		for _, it := range call {
			if it.SKU == sku {
				distinct[it.EventID] = true
			}
		}
	}
	return len(distinct)
}

func TestW3AWaitingItemPastTheItemAgeIsRefusedForGood(t *testing.T) {
	f, client, rec := newWaitingFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	f.br.MaxItemAge = 7 * 86400
	ws := clock.Now().Unix() - 8*86400 - 120
	items := []AccountItem{
		{EventID: eventID("prov-1", "sbx-1", "cpu", ws), WindowStart: ws, WindowEnd: ws + 60, AccountID: "acc-1",
			PrincipalID: "pr-1", KeyID: "key-1", SKU: "cpu", Unit: "1000 cpu-seconds", QuantityMicros: 120000,
			RateMicros: 1000, AmountMicros: 120, ProviderMicros: 120, ProviderID: "prov-1", Resource: "sbx-1"},
		{EventID: eventID("prov-1", "sbx-1", "mem", ws), WindowStart: ws, WindowEnd: ws + 60, AccountID: "acc-1",
			PrincipalID: "pr-1", KeyID: "key-1", SKU: "mem", Unit: "1000 GB-seconds", QuantityMicros: 240000,
			RateMicros: 2000, AmountMicros: 480, ProviderMicros: 480, ProviderID: "prov-1", Resource: "sbx-1"},
		{EventID: eventID("prov-1", "sbx-1", "disk", ws), WindowStart: ws, WindowEnd: ws + 60, AccountID: "acc-1",
			PrincipalID: "pr-1", KeyID: "key-1", SKU: "disk", Unit: "1000 GB-minutes", QuantityMicros: 10000,
			RateMicros: 3000, AmountMicros: 30, ProviderMicros: 30, ProviderID: "prov-1", Resource: "sbx-1"},
	}
	answer, _ := json.Marshal(ItemAnswer{Verdict: "continue"})
	itemJSON, _ := json.Marshal(map[string]any{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-1",
		"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false, "window_start": ws, "window_end": ws + 60})
	if err := f.store.InsertUsageWindow(context.Background(), "prov-1", "sbx-1", ws, itemJSON, nil, answer, items); err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		client.ForceRefusal(it.EventID, "unknown_sku")
	}
	for range 5 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	_, never, _ := w3Row(t, f, ws)
	if never == 0 {
		t.Fatal("a minute whose items are too old to ever be taken is not refused for good")
	}
	if n := len(rec.ofKind("acct_item_rejected")); n == 0 {
		t.Fatal("nobody heard of the minute that can never be taken")
	}
	if spent := w3Spend(t, f, "acc-1"); spent != 0 {
		t.Fatalf("the refused minute's %d stay on the spend", spent)
	}
}

type w3DroppingClient struct {
	*m2Accounts
	missing atomic.Bool
}

func (c *w3DroppingClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	if c.missing.Load() {
		return nil, nil, context.DeadlineExceeded
	}
	return c.m2Accounts.ReportUsage(ctx, items)
}

func TestW3WithoutAnOutcomeTheItemIsTriedAgainAndHoldsUpNobodyForever(t *testing.T) {
	f, _, _ := newWaitingFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	f.br.MaxItemAge = 7 * 86400
	client := &w3DroppingClient{m2Accounts: newM2Accounts(0)}
	f.br.Accounts = client
	forward := clock.Now().Unix() - 180
	afterward := clock.Now().Unix() - 120
	first := m2Report(t, f.br, forward, 60)
	second := m2Report(t, f.br, afterward, 60)
	client.missing.Store(true)
	for range 6 {
		_ = f.br.DrainOutbox(context.Background(), 100)
	}
	if sentAt, _, _ := w3Row(t, f, forward); sentAt != 0 {
		t.Fatalf("a minute without an outcome is settled: %d", sentAt)
	}
	if sentAt, _, _ := w3Row(t, f, afterward); sentAt != 0 {
		t.Fatal("the minute without an outcome held up the later minute of its account")
	}
	client.missing.Store(false)
	for range 3 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if sentAt, _, _ := w3Row(t, f, forward); sentAt == 0 {
		t.Fatal("after the answer comes the minute is not settled")
	}
	if sentAt, _, _ := w3Row(t, f, afterward); sentAt == 0 {
		t.Fatal("the later minute is not settled")
	}
	if spent, want := w3Spend(t, f, "acc-1"), m2Total(first)+m2Total(second); spent != want {
		t.Fatalf("the spend holds %d, want %d", spent, want)
	}
}

type w3FailingStore struct {
	*SQLiteStore
	failMark atomic.Bool
}

func (s *w3FailingStore) MarkOutboxOutcomes(ctx context.Context, results []OutboxResult, now int64) error {
	if s.failMark.Load() {
		return context.DeadlineExceeded
	}
	return s.SQLiteStore.MarkOutboxOutcomes(ctx, results, now)
}

func TestW3TheEndBetweenTheCallAndTheWriteLosesNothing(t *testing.T) {
	f, _, _ := newWaitingFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	f.br.MaxItemAge = 7 * 86400
	store := &w3FailingStore{SQLiteStore: f.store}
	f.br.Store = store
	client := newM2Accounts(0)
	f.br.Accounts = client
	ws := clock.Now().Unix() - 120
	items := m2Report(t, f.br, ws, 60)
	store.failMark.Store(true)
	_ = f.br.DrainOutbox(context.Background(), 100)
	if sentAt, _, _ := w3Row(t, f, ws); sentAt != 0 {
		t.Fatal("the write was made although the store failed")
	}
	if spent := w3Spend(t, f, "acc-1"); spent != m2Total(items) {
		t.Fatalf("the spend holds %d after a lost write", spent)
	}
	store.failMark.Store(false)
	for range 3 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if sentAt, _, _ := w3Row(t, f, ws); sentAt == 0 {
		t.Fatal("after the retry the minute is not settled")
	}
	if spent := w3Spend(t, f, "acc-1"); spent != m2Total(items) {
		t.Fatalf("the crash settled the minute twice: the spend holds %d, want %d", spent, m2Total(items))
	}
}

func w3EmptyRow(t *testing.T, f *usageFixture, ws int64) {
	t.Helper()
	if _, err := f.store.db.Exec(`INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
		VALUES ('prov-1','sbx-empty',?,'acc-1','pr-1','key-1',0,'[]',?)`, ws, ws); err != nil {
		t.Fatal(err)
	}
}

func TestW3ARowWithoutItemsIsSettledWithoutACall(t *testing.T) {
	f, client, _ := newWaitingFixture(t)
	ws := f.br.Now().Unix() - 120
	w3EmptyRow(t, f, ws)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	var sent int64
	if err := f.store.db.QueryRow(`SELECT sent_at FROM account_outbox WHERE sandbox_id='sbx-empty' AND window_start=?`, ws).Scan(&sent); err != nil {
		t.Fatal(err)
	}
	if sent == 0 {
		t.Fatal("a row without items waits for a call that never needs to be made")
	}
	if calls := len(client.calls); calls != 0 {
		t.Fatalf("the row without items made %d calls", calls)
	}
	wsLater := f.br.Now().Unix() - 60
	w3EmptyRow(t, f, ws+60)
	m2Report(t, f.br, wsLater, 60)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if err := f.store.db.QueryRow(`SELECT sent_at FROM account_outbox WHERE sandbox_id=? AND window_start=?`, "sbx-empty", ws+60).Scan(&sent); err != nil {
		t.Fatal(err)
	}
	if sent == 0 {
		t.Fatal("beside a normal minute the row without items was not settled either")
	}
}

type w3ShortAnswerClient struct {
	inner *m2Accounts
	miss  map[string]bool
	mu    sync.Mutex
}

func (c *w3ShortAnswerClient) LookupKey(context.Context, string) (Key, error) {
	return Key{}, ErrKeyUnknown
}
func (c *w3ShortAnswerClient) Verdict(_ context.Context, acc, pr, key string) (Verdict, error) {
	return Verdict{AccountID: acc, PrincipalID: pr, KeyID: key, Serve: true,
		Scopes: []Scope{{Kind: "account", ID: acc}}}, nil
}
func (c *w3ShortAnswerClient) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, c.Verdict, entries)
}
func (c *w3ShortAnswerClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	c.mu.Lock()
	miss := map[string]bool{}
	for k := range c.miss {
		miss[k] = true
	}
	c.mu.Unlock()
	var sent []UsageItemReport
	for _, it := range items {
		if miss[it.EventID] {
			continue
		}
		sent = append(sent, it)
	}
	kept, _, err := c.inner.ReportUsage(ctx, sent)
	if err != nil {
		return nil, nil, err
	}
	byID := map[string]ItemOutcome{}
	for _, oc := range kept {
		byID[oc.EventID] = oc
	}
	out := []ItemOutcome{}
	for _, it := range items {
		if miss[it.EventID] {
			continue
		}
		out = append(out, byID[it.EventID])
	}
	return out, nil, nil
}
func (c *w3ShortAnswerClient) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}
func (c *w3ShortAnswerClient) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func TestW3AnItemWithoutAnOutcomeStaysWaitingBesideTheOthers(t *testing.T) {
	f, _, rec := newWaitingFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	f.br.MaxItemAge = 7 * 86400
	client := &w3ShortAnswerClient{inner: newM2Accounts(0)}
	f.br.Accounts = client
	ws := clock.Now().Unix() - 120
	items := m2Report(t, f.br, ws, 60)
	bySKU := m2ItemsBySKU(items)
	client.mu.Lock()
	client.miss = map[string]bool{bySKU["disk"].EventID: true}
	client.mu.Unlock()
	refused := map[string]string{bySKU["cpu"].EventID: "bad_item"}
	f2 := newM2Accounts(0)
	_ = f2
	client.inner.mu.Lock()
	for k, v := range refused {
		client.inner.refused[k] = v
	}
	client.inner.mu.Unlock()
	for range 5 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if n := w3SentCount(client.inner, bySKU["mem"].EventID); n != 1 {
		t.Fatalf("the mem item of the unanswered minute went out %d times in five passes, want once", n)
	}
	if n := len(rec.ofKind("acct_item_rejected")); n != 1 {
		t.Fatalf("the refused cpu raised %d alerts in five passes, want one", n)
	}
	if _, _, kept := w3Row(t, f, ws); len(kept) != 1 || kept[0].SKU != "disk" {
		t.Fatalf("the row keeps %+v, want only the item that has no outcome", kept)
	}
	client.mu.Lock()
	client.miss = map[string]bool{}
	client.mu.Unlock()
	clock.advance(10 * time.Minute)
	for range 3 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if sent, _, _ := w3Row(t, f, ws); sent == 0 {
		t.Fatal("after the outcome comes the minute is not settled")
	}
	var minutes, micros int64
	if err := f.store.db.QueryRow(`SELECT minutes, account_micros FROM usage_days`).Scan(&minutes, &micros); err == sql.ErrNoRows {
		t.Log("no clean happened")
	}
}

func TestW3AMinuteWhoseItemsWereTakenInTwoCallsCountsAsCharged(t *testing.T) {
	f, client, _ := newWaitingFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	f.br.MaxItemAge = 7 * 86400
	ws := clock.Now().Unix() - 120
	items := m2Report(t, f.br, ws, 60)
	bySKU := m2ItemsBySKU(items)
	client.ForceRefusal(bySKU["disk"].EventID, "unknown_sku")
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	var charged int64
	f.store.db.QueryRow(`SELECT charged FROM usage_windows WHERE window_start=?`, ws).Scan(&charged)
	if charged != 0 {
		t.Fatalf("the minute that still waits counts as charged=%d", charged)
	}
	client.ForceRefusal(bySKU["disk"].EventID, "bad_item")
	clock.advance(10 * time.Minute)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	f.store.db.QueryRow(`SELECT charged FROM usage_windows WHERE window_start=?`, ws).Scan(&charged)
	if charged != 1 {
		t.Fatalf("a minute whose cpu was taken in the first call and whose disk was refused in the second counts as charged=%d, the taken part is lost", charged)
	}
}

func TestW3AMinuteSettledInOneCallCarriesNoListOfTakenItems(t *testing.T) {
	f, _, _ := newWaitingFixture(t)
	ws := f.br.Now().Unix() - 120
	m2Report(t, f.br, ws, 60)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	var taken []byte
	if err := f.store.db.QueryRow(`SELECT taken_items FROM usage_windows WHERE window_start=?`, ws).Scan(&taken); err != nil {
		t.Fatal(err)
	}
	if string(taken) != "[]" {
		t.Fatalf("a minute settled in one call carries %s of taken items for nothing", taken)
	}
}
