package acctbroker

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	verdictStaleSecs      = 15 * 60
	refreshOrderMinAge    = 5 * time.Minute
	refreshTripleBackoff  = time.Minute
	refreshBackoffMax     = 5 * time.Minute
	refreshMaxConcurrency = 4
	refreshBatchLimit     = 8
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
	unique := map[tripleKey]bool{}
	batch := make([]tripleKey, 0, len(triples))
	for _, tv := range triples {
		k := tripleKey{tv.AccountID, tv.PrincipalID, tv.KeyID}
		if unique[k] {
			continue
		}
		unique[k] = true
		if len(batch) < refreshBatchLimit {
			batch = append(batch, k)
		}
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, refreshMaxConcurrency)
	var mu sync.Mutex
	for _, k := range batch {
		if !b.refreshBackoff.due(k, now) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(k tripleKey) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := b.refreshTriple(ctx, k.account, k.principal, k.key); err != nil {
				cut := ctx.Err() != nil
				b.refreshBackoff.record(k, !cut, now)
				mu.Lock()
				if cut {
					zap.L().Warn("triple refresh was cut off by the pass deadline",
						zap.String("account", k.account), zap.String("key", k.key), zap.Error(err))
				} else {
					zap.L().Warn("triple refresh failed; backed off",
						zap.String("account", k.account), zap.String("key", k.key), zap.Error(err))
				}
				mu.Unlock()
				return
			}
			b.refreshBackoff.record(k, false, now)
		}(k)
	}
	wg.Wait()
	return nil
}
