package acctbroker

import "context"

func (b *Broker) lockAccount(accountID string) (unlock func()) {
	unlock, _ = b.acctLocks.Lock(context.Background(), accountID)
	return unlock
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

// w is the newest minute that was reported, empty when there is none.
func orderAtRest(o *Order, w OrderWindow, now int64) bool {
	if stopInForce(o) && now >= stopCountsFrom(o) {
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
			if o.State == OrderOpen &&
				orderAtRest(o, windows[OrderWindowKey{ProviderAppID: o.ProviderAppID, SandboxID: o.SandboxID}], b.Now().Unix()) {
				continue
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
