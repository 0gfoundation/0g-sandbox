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
	verdictStaleSecs      = 15 * 60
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

func (b *Broker) RefreshOpenOrderTriples(ctx context.Context) error {
	now := b.Now()
	cutoff := now.Add(-refreshOrderMinAge).Unix()
	triples, err := b.Store.OpenOrderTriples(ctx, cutoff)
	if err != nil {
		return err
	}
	oldestAge := int64(0)
	var oldest time.Time
	due := make([]tripleKey, 0, len(triples))
	unique := map[tripleKey]bool{}
	for _, tv := range triples {
		k := tripleKey{tv.AccountID, tv.PrincipalID, tv.KeyID}
		if unique[k] {
			continue
		}
		unique[k] = true
		if oldest.IsZero() || tv.RefreshedAt < oldest.Unix() {
			oldest = time.Unix(tv.RefreshedAt, 0)
		}
		if !b.refreshBackoff.due(k, now) {
			continue
		}
		due = append(due, k)
	}
	if !oldest.IsZero() {
		oldestAge = int64(now.Sub(oldest).Seconds())
	}
	batchSize := len(unique)/5 + int(b.refreshDeficit.Load())
	if len(unique)%5 > 0 {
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
	var wg sync.WaitGroup
	sem := make(chan struct{}, refreshMaxConcurrency)
	var mu sync.Mutex
	failed := 0
	read := 0
	for _, k := range due {
		wg.Add(1)
		sem <- struct{}{}
		go func(k tripleKey) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				if r := recover(); r != nil {
					zap.L().Error("a triple refresh worker panicked",
						zap.String("account", k.account), zap.String("key", k.key), zap.Any("panic", r))
					b.alertNow(alert.KindWorkerPanic, "a triple refresh worker panicked; the triple keeps its backoff",
						map[string]any{"worker": "triple_refresh", "account": k.account, "key": k.key, "panic": fmt.Sprint(r)})
					b.refreshBackoff.record(k, true, now)
					mu.Lock()
					failed++
					mu.Unlock()
				}
			}()
			readCtx, cancel := context.WithTimeout(ctx, refreshReadDeadline)
			defer cancel()
			if err := b.refreshTriple(readCtx, k.account, k.principal, k.key); err != nil {
				cut := ctx.Err() != nil
				b.refreshBackoff.record(k, !cut, now)
				mu.Lock()
				if cut {
					zap.L().Warn("triple refresh was cut off by the pass deadline",
						zap.String("account", k.account), zap.String("key", k.key), zap.Error(err))
				} else {
					failed++
					zap.L().Warn("triple refresh failed; backed off",
						zap.String("account", k.account), zap.String("key", k.key), zap.Error(err))
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			read++
			mu.Unlock()
			b.refreshBackoff.record(k, false, now)
		}(k)
	}
	wg.Wait()
	zap.L().Info("open-order verdict refresh pass",
		zap.Int("due", len(due)), zap.Int("read", read), zap.Int("failed", failed),
		zap.Int64("oldest_age_secs", oldestAge))
	deficitDelta += int64(failed)
	next := b.refreshDeficit.Load() + deficitDelta
	if next < 0 {
		next = 0
	}
	if next > int64(len(unique)) {
		next = int64(len(unique))
	}
	b.refreshDeficit.Store(next)
	return nil
}
