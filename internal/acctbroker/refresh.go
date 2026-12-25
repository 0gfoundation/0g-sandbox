package acctbroker

import (
	"context"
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
	oldestAge := int64(0)
	var oldest time.Time
	payers = onePerTriple(payers)
	due := make([]payer, 0, len(payers))
	for _, p := range payers {
		if oldest.IsZero() || p.refreshedAt < oldest.Unix() {
			oldest = time.Unix(p.refreshedAt, 0)
		}
		if b.refreshBackoff.due(tripleKey{p.account, p.principal, p.key}, now) {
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
	b.overdueMu.Lock()
	for k, p := range b.overdue {
		if !seen[k] {
			seen[k] = true
			due = append(due, p)
		}
	}
	b.overdueMu.Unlock()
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
			b.overdueMu.Lock()
			delete(b.overdue, k)
			b.overdueMu.Unlock()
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
	return nil
}
