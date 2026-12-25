package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
)

const (
	refreshTripleBackoff  = time.Minute
	refreshBackoffMax     = 5 * time.Minute
	refreshMaxConcurrency = 8
	refreshReadDeadline   = 5 * time.Second
	refreshReReadWindow   = 5 * time.Minute
	refreshMarkedEvery    = time.Minute
)

const (
	verdictRefreshAge  = 4 * time.Minute
	verdictCallTime    = 10 * time.Second
	verdictCallsAtOnce = 4
)

type tripleKey struct {
	account, principal, key string
}

// refreshBackoff lives in memory: when a key was last tried and when it may be tried again. A lookup that failed waits
// 1, 2, 4 and then every 5 minutes; a marked key is tried every minute. It forgets every key that is not in the list of
// the pass it sees.
type refreshBackoff struct {
	mu      sync.Mutex
	next    map[string]time.Time
	last    map[string]time.Duration
	triedAt map[string]time.Time
}

func (r *refreshBackoff) forgettable() {
	if r.next == nil {
		r.next = map[string]time.Time{}
		r.last = map[string]time.Duration{}
		r.triedAt = map[string]time.Time{}
	}
}

func (r *refreshBackoff) retain(keys map[string]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.next {
		if !keys[k] {
			delete(r.next, k)
			delete(r.last, k)
			delete(r.triedAt, k)
		}
	}
}

func (r *refreshBackoff) due(keyID string, marked bool, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if marked {
		return !now.Before(r.next[keyID])
	}
	return !now.Before(r.next[keyID])
}

func (r *refreshBackoff) record(keyID string, failed, marked bool, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forgettable()
	r.triedAt[keyID] = now
	if !failed {
		delete(r.next, keyID)
		delete(r.last, keyID)
		return
	}
	d := refreshTripleBackoff
	if marked {
		r.last[keyID] = d
		r.next[keyID] = now.Add(d)
		return
	}
	if prev, ok := r.last[keyID]; ok {
		d = prev * 2
		if d > refreshBackoffMax {
			d = refreshBackoffMax
		}
	}
	r.last[keyID] = d
	r.next[keyID] = now.Add(d)
}

func (r *refreshBackoff) lastActivity(keyID string, keyAt int64) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.triedAt[keyID]; ok {
		if keyAt == 0 || t.Unix() > keyAt {
			return t
		}
	}
	return time.Unix(keyAt, 0)
}

// onePerTriple keeps the order of the payers. An order from before the wallets
// were written down has none; another one of the same payer lends it its own.
func onePerTriple(payers []payer) []payer {
	at := make(map[tripleKey]int, len(payers))
	out := make([]payer, 0, len(payers))
	for _, p := range payers {
		k := tripleKey{p.account, p.principal, p.key}
		i, seen := at[k]
		if !seen {
			at[k] = len(out)
			out = append(out, p)
		} else if out[i].address == "" {
			out[i].address = p.address
		}
	}
	return out
}

func (b *Broker) RefreshOpenOrderTriples(ctx context.Context) error {
	now := b.Now()
	payers, err := b.Store.OpenOrderPayers(ctx)
	if err != nil {
		return err
	}
	payers = onePerTriple(payers)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		b.askStaleVerdicts(ctx, payers, now)
	}()
	go func() {
		defer wg.Done()
		b.refreshKeys(ctx, payers, now)
	}()
	wg.Wait()
	return nil
}

func (b *Broker) askStaleVerdicts(ctx context.Context, payers []payer, now time.Time) {
	stale := int64(verdictRefreshAge / time.Second)
	want := make([]payer, 0, len(payers))
	for _, p := range payers {
		if p.refreshedAt == 0 || now.Unix()-p.refreshedAt > stale {
			want = append(want, p)
		}
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, verdictCallsAtOnce)
	for start := 0; start < len(want); start += VerdictsAtOnce {
		end := min(start+VerdictsAtOnce, len(want))
		chunk := want[start:end]
		wg.Add(1)
		go func() {
			defer wg.Done()
			b.askVerdictChunk(ctx, &wg, sem, chunk, now)
		}()
	}
	wg.Wait()
}

// askVerdictChunk asks a verdict call and stores all of its answers in one transaction. A call the service refuses as
// it stands is asked again at once in two halves, down to a single entry; any other error leaves its payers for the
// next pass; an entry's own error leaves what is stored about that payer.
func (b *Broker) askVerdictChunk(ctx context.Context, wg *sync.WaitGroup, sem chan struct{}, chunk []payer, now time.Time) {
	defer func() {
		if r := recover(); r != nil {
			zap.L().Error("a verdict call worker panicked",
				zap.Int("payers", len(chunk)), zap.Any("panic", r))
			b.alertNow(alert.KindWorkerPanic, "a verdict call worker panicked; its payers are asked again in the next pass",
				map[string]any{"worker": "verdict_call", "payers": len(chunk), "panic": fmt.Sprint(r)})
		}
	}()
	if ctx.Err() != nil {
		return
	}
	sem <- struct{}{}
	defer func() { <-sem }()
	callCtx, cancel := context.WithTimeout(ctx, verdictCallTime)
	defer cancel()
	begun := b.Now().Unix()
	entries := make([]VerdictEntry, len(chunk))
	for i, p := range chunk {
		entries[i] = VerdictEntry{AccountID: p.account, PrincipalID: p.principal, KeyID: p.key}
	}
	answers, err := b.Accounts.Verdicts(callCtx, entries)
	cancel()
	if err != nil {
		if errors.Is(err, ErrRefused) && len(chunk) > 1 {
			mid := len(chunk) / 2
			wg.Add(2)
			go func() {
				defer wg.Done()
				b.askVerdictChunk(ctx, wg, sem, chunk[:mid], now)
			}()
			go func() {
				defer wg.Done()
				b.askVerdictChunk(ctx, wg, sem, chunk[mid:], now)
			}()
			return
		}
		if ctx.Err() == nil {
			zap.L().Warn("a verdict call failed; its payers are asked again in the next pass", zap.Int("payers", len(chunk)), zap.Error(err))
		}
		return
	}
	if len(answers) != len(entries) {
		zap.L().Warn("the account service answered a verdict call without one answer per entry",
			zap.Int("entries", len(entries)), zap.Int("answers", len(answers)))
		return
	}
	tvs := make([]TripleVerdict, 0, len(answers))
	for i, a := range answers {
		if a.Err != nil {
			continue
		}
		v := a.Verdict
		p := chunk[i]
		if v.AccountID == "" && v.Scopes == nil {
			v.AccountID = p.account
		}
		if v.PrincipalID == "" {
			v.PrincipalID = p.principal
		}
		if v.KeyID == "" {
			v.KeyID = p.key
		}
		id, ok := verdictAccountID(v)
		if !ok {
			continue
		}
		tvs = append(tvs, TripleVerdict{AccountID: id, PrincipalID: v.PrincipalID, KeyID: v.KeyID,
			Serve: v.Serve, Reason: v.Reason, PayerID: sponsorOf(id, v), Scopes: v.Scopes,
			RefreshedAt: begun, WrittenAt: b.Now().Unix(), Cursor: v.Cursor})
	}
	if err := b.Store.SetTripleVerdicts(ctx, tvs); err != nil {
		zap.L().Warn("could not store the answers of a verdict call", zap.Error(err))
	}
}

// refreshKeys reads the keys of the pass: the marked ones first, then those looked up more than five minutes ago or
// never, in each group the one tried or looked up longest ago first, at most eight at a time until the pass has no
// time left. A payer without a wallet cannot have its key looked up and is read only while it is marked.
func (b *Broker) refreshKeys(ctx context.Context, payers []payer, now time.Time) {
	inPass := map[string]bool{}
	for _, p := range payers {
		if p.key != "" {
			inPass[p.key] = true
		}
	}
	b.refreshBackoff.retain(inPass)
	byActivity := func(group []payer) {
		sort.SliceStable(group, func(i, j int) bool {
			return b.refreshBackoff.lastActivity(group[i].key, group[i].keyAt).
				Before(b.refreshBackoff.lastActivity(group[j].key, group[j].keyAt))
		})
	}
	marked := make([]payer, 0, len(payers))
	due := make([]payer, 0, len(payers))
	oldest := int64(0)
	for _, p := range payers {
		if p.refreshedAt > 0 && (oldest == 0 || p.refreshedAt < oldest) {
			oldest = p.refreshedAt
		}
		if p.markedAt > 0 {
			if b.refreshBackoff.due(p.key, true, now) {
				marked = append(marked, p)
			}
			continue
		}
		if p.address == "" {
			continue
		}
		if p.keyAt == 0 || now.Unix()-p.keyAt > int64(refreshReReadWindow/time.Second) {
			if b.refreshBackoff.due(p.key, false, now) {
				due = append(due, p)
			}
		}
	}
	byActivity(marked)
	byActivity(due)
	read := 0
	failed := 0
	var mu sync.Mutex
	b.readPayers(ctx, append(marked, due...), func(p payer, err error) {
		mu.Lock()
		defer mu.Unlock()
		switch err.(type) {
		case nil:
			read++
			b.refreshBackoff.record(p.key, false, p.markedAt > 0, now)
		case payerPanic:
			failed++
			zap.L().Error("a payer refresh worker panicked",
				zap.String("account", p.account), zap.String("key", p.key))
			b.alertNow(alert.KindWorkerPanic, "a payer refresh worker panicked; the payer keeps its backoff",
				map[string]any{"worker": "payer_refresh", "payer": p.account + "/" + p.key})
			b.refreshBackoff.record(p.key, true, p.markedAt > 0, now)
		default:
			if ctx.Err() != nil {
				return
			}
			failed++
			zap.L().Warn("payer refresh failed; backed off",
				zap.String("account", p.account), zap.String("key", p.key))
			b.refreshBackoff.record(p.key, true, p.markedAt > 0, now)
		}
	})
	oldestAge := int64(0)
	if oldest > 0 {
		oldestAge = now.Unix() - oldest
	}
	zap.L().Info("open-order key refresh pass",
		zap.Int("due", len(marked)+len(due)), zap.Int("read", read), zap.Int("failed", failed),
		zap.Int64("oldest_age_secs", oldestAge))
}
