package acctbroker

import (
	"context"
	"sync"
)

type keyedLock struct {
	mu   sync.Mutex
	refs int
}

func (b *Broker) lockAccount(accountID string) func() {
	b.acctLockMu.Lock()
	if b.acctLocks == nil {
		b.acctLocks = map[string]*keyedLock{}
	}
	e := b.acctLocks[accountID]
	if e == nil {
		e = &keyedLock{}
		b.acctLocks[accountID] = e
	}
	e.refs++
	b.acctLockMu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		b.acctLockMu.Lock()
		e.refs--
		if e.refs == 0 && b.acctLocks[accountID] == e {
			delete(b.acctLocks, accountID)
		}
		b.acctLockMu.Unlock()
	}
}

type coverResult struct {
	Short  bool
	Exact  bool
	Needed int64
	Left   int64
	Err    error
}

// A sandbox that is being created or restored reports minutes without a run
// second for a while. It counts as running until it has run once since its last
// start, or until nothing came of that start for this long.
const comingUpSecs = 1800

func orderAtRest(o *Order, w OrderWindow, now int64) bool {
	if stopInForce(o) {
		return true
	}
	since := max(o.StartedAt, o.CreatedAt)
	if w.RunSecs != 0 || w.WindowStart <= since {
		return false
	}
	return w.RanSince || now-since > comingUpSecs
}

func scopeCountsScope(sc Scope, o *Order) bool {
	switch sc.Kind {
	case "principal":
		return o.PrincipalID == sc.ID
	case "key":
		return o.KeyID == sc.ID
	}
	return true
}

func (b *Broker) scopeCover(ctx context.Context, accountID, skipOrderID string, verdict Verdict, newCost int64, newCostOK bool) coverResult {
	if !newCostOK {
		return coverResult{Short: true, Exact: false}
	}
	orders, err := b.Store.ListOrdersByAccount(ctx, accountID, OrderPlacing, OrderOpen)
	if err != nil {
		return coverResult{Err: err}
	}
	windows := map[OrderWindowKey]OrderWindow{}
	if len(orders) > 0 {
		windows, err = b.Store.NewestOrderWindowsByAccount(ctx, accountID)
		if err != nil {
			return coverResult{Err: err}
		}
	}
	for i := range verdict.Scopes {
		sc := &verdict.Scopes[i]
		if sc.LeftMicros == nil {
			continue
		}
		needed := newCost
		exact := true
		for j := range orders {
			o := &orders[j]
			if o.ID == skipOrderID || o.State == OrderClosed || o.State == OrderAbandoned {
				continue
			}
			if o.State == OrderOpen {
				if stopInForce(o) {
					continue
				}
				key := OrderWindowKey{ProviderAppID: o.ProviderAppID, SandboxID: o.SandboxID}
				if w, ok := windows[key]; ok && orderAtRest(o, w, b.Now().Unix()) {
					continue
				}
			}
			if !scopeCountsScope(*sc, o) {
				continue
			}
			cost, ok := checkedPrecheckCost(o.CPU, o.MemGB, o.DiskGB, &o.Rate)
			if !ok {
				exact = false
				break
			}
			sum := needed + cost
			if sum < needed {
				exact = false
				break
			}
			needed = sum
		}
		if !exact || *sc.LeftMicros < needed {
			return coverResult{Short: true, Exact: exact, Needed: needed, Left: *sc.LeftMicros}
		}
	}
	return coverResult{}
}

func insufficientBalanceBody(res coverResult) []byte {
	m := map[string]any{"error": "insufficient_balance"}
	if res.Exact {
		m["needed_micros"] = res.Needed
		m["left_micros"] = res.Left
	}
	return writeJSON(0, m)
}

func insufficientBalanceExtra(res coverResult) map[string]any {
	if res.Exact {
		return map[string]any{"needed_micros": res.Needed, "left_micros": res.Left}
	}
	return nil
}
