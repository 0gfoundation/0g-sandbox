package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
)

const (
	refreshOrderMinAge    = 5 * time.Minute
	refreshReReadWindow   = 5 * time.Minute
	refreshTripleBackoff  = time.Minute
	refreshBackoffMax     = 5 * time.Minute
	refreshMaxConcurrency = 8
	refreshMinBatch       = 8
	refreshReadDeadline   = 5 * time.Second
)

const (
	verdictRefreshAge  = 4 * time.Minute
	verdictCallTime    = 10 * time.Second
	verdictCallsAtOnce = 4
)

type tripleKey struct {
	account, principal, key string
}

type refreshBackoff struct {
	mu   sync.Mutex
	next map[tripleKey]time.Time
	last map[tripleKey]time.Duration
}

func (r *refreshBackoff) due(k tripleKey, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !now.Before(r.next[k])
}

func (r *refreshBackoff) record(k tripleKey, failed bool, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.next == nil {
		r.next = map[tripleKey]time.Time{}
		r.last = map[tripleKey]time.Duration{}
	}
	if !failed {
		delete(r.next, k)
		delete(r.last, k)
		return
	}
	d := refreshTripleBackoff
	if prev, ok := r.last[k]; ok {
		d = prev * 2
		if d > refreshBackoffMax {
			d = refreshBackoffMax
		}
	}
	r.last[k] = d
	r.next[k] = now.Add(d)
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
	cutoff := now.Add(-refreshOrderMinAge).Unix()
	payers, err := b.Store.OpenOrderPayers(ctx, cutoff)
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

func (b *Broker) refreshKeys(ctx context.Context, payers []payer, now time.Time) {
	oldestAge := int64(0)
	var oldest time.Time
	due := make([]payer, 0, len(payers))
	for _, p := range payers {
		if oldest.IsZero() || p.refreshedAt < oldest.Unix() {
			oldest = time.Unix(p.refreshedAt, 0)
		}
		if p.address != "" && b.refreshBackoff.due(tripleKey{p.account, p.principal, p.key}, now) {
			due = append(due, p)
		}
	}
	if !oldest.IsZero() {
		oldestAge = int64(now.Sub(oldest).Seconds())
	}
	batchSize := len(payers)/5 + int(b.refreshDeficit.Load())
	if len(payers)%5 > 0 {
		batchSize++
	}
	if batchSize < refreshMinBatch {
		batchSize = refreshMinBatch
	}
	var deficitDelta int64
	if len(due) > batchSize {
		due = due[:batchSize]
	} else {
		deficitDelta = -int64(batchSize - len(due))
	}
	seen := map[tripleKey]bool{}
	for _, p := range due {
		seen[tripleKey{p.account, p.principal, p.key}] = true
	}
	for _, p := range payers {
		if p.markedAt > 0 && !seen[tripleKey{p.account, p.principal, p.key}] {
			seen[tripleKey{p.account, p.principal, p.key}] = true
			due = append(due, p)
		}
	}
	var mu sync.Mutex
	failed := 0
	read := 0
	b.readPayers(ctx, due, func(p payer, err error) {
		k := tripleKey{p.account, p.principal, p.key}
		switch e := err.(type) {
		case nil:
			mu.Lock()
			read++
			mu.Unlock()
			b.refreshBackoff.record(k, false, now)
		case payerPanic:
			zap.L().Error("a payer refresh worker panicked",
				zap.String("account", p.account), zap.String("key", p.key), zap.Any("panic", e.v))
			b.alertNow(alert.KindWorkerPanic, "a payer refresh worker panicked; the payer keeps its backoff",
				map[string]any{"worker": "payer_refresh", "payer": p.account + "/" + p.key, "panic": fmt.Sprint(e.v)})
			b.refreshBackoff.record(k, true, now)
			mu.Lock()
			failed++
			mu.Unlock()
		default:
			cut := ctx.Err() != nil
			b.refreshBackoff.record(k, !cut, now)
			mu.Lock()
			if cut {
				zap.L().Warn("payer refresh was cut off by the pass deadline",
					zap.String("account", p.account), zap.String("key", p.key), zap.Error(err))
			} else {
				failed++
				zap.L().Warn("payer refresh failed; backed off",
					zap.String("account", p.account), zap.String("key", p.key), zap.Error(err))
			}
			mu.Unlock()
		}
	})
	zap.L().Info("open-order verdict refresh pass",
		zap.Int("due", len(due)), zap.Int("read", read), zap.Int("failed", failed),
		zap.Int64("oldest_age_secs", oldestAge))
	deficitDelta += int64(failed)
	next := b.refreshDeficit.Load() + deficitDelta
	if next < 0 {
		next = 0
	}
	if next > int64(len(payers)) {
		next = int64(len(payers))
	}
	b.refreshDeficit.Store(next)
}
