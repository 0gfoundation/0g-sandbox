package acctbroker

import (
	"cmp"
	"context"
)

func (b *Broker) lockAccount(accountID string) (unlock func()) {
	unlock, _ = b.acctLocks.Lock(context.Background(), accountID)
	return unlock
}

type coverResult struct {
	Short     bool
	ShortKind string // the kind of the scope that has too little
	Exact     bool
	Own       int64 // of Needed, what the sandbox asked for needs itself
	Needed    int64
	Left      int64
	Err       error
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
	now := b.Now().Unix()
	var accountOrders []Order
	var accountWindows map[OrderWindowKey]OrderWindow
	accountLoaded := false
	loadAccount := func() error {
		if accountLoaded {
			return nil
		}
		orders, err := b.Store.ListOrdersByAccount(ctx, accountID, OrderPlacing, OrderOpen)
		if err != nil {
			return err
		}
		windows := map[OrderWindowKey]OrderWindow{}
		if len(orders) > 0 {
			windows, err = b.Store.NewestOrderWindowsByAccount(ctx, accountID)
			if err != nil {
				return err
			}
		}
		accountOrders, accountWindows, accountLoaded = orders, windows, true
		return nil
	}
	payerLoaded := ""
	var payerOrders []Order
	var payerWindows map[OrderWindowKey]OrderWindow
	loadPayer := func(payerID string) error {
		if payerLoaded == payerID {
			return nil
		}
		orders, err := b.Store.ListOrdersOfPayer(ctx, payerID)
		if err != nil {
			return err
		}
		windows := map[OrderWindowKey]OrderWindow{}
		if len(orders) > 0 {
			windows, err = b.Store.NewestOrderWindowsOfPayer(ctx, payerID)
			if err != nil {
				return err
			}
		}
		payerOrders, payerWindows, payerLoaded = orders, windows, payerID
		return nil
	}
	sums := &waitingSums{ctx: ctx}
	for i := range verdict.Scopes {
		sc := &verdict.Scopes[i]
		if sc.LeftMicros == nil {
			continue
		}
		var orders []Order
		var windows map[OrderWindowKey]OrderWindow
		if sc.Kind == "payer" {
			if err := loadPayer(payerOf(verdict, *sc, accountID)); err != nil {
				return coverResult{Err: err}
			}
			orders, windows = payerOrders, payerWindows
		} else {
			if err := loadAccount(); err != nil {
				return coverResult{Err: err}
			}
			orders, windows = accountOrders, accountWindows
		}
		waiting := b.waitingOf(sums, sc.Kind, waitingScopeID(sc.Kind, sc.ID, verdict.PayerID, accountID))
		if sums.err != nil {
			return coverResult{Err: sums.err}
		}
		left := max(*sc.LeftMicros-waiting, 0)
		needed := newCost
		exact := true
		for j := range orders {
			o := &orders[j]
			if o.ID == skipOrderID || o.State == OrderClosed || o.State == OrderAbandoned {
				continue
			}
			if o.State == OrderOpen &&
				orderAtRest(o, windows[OrderWindowKey{ProviderAppID: o.ProviderAppID, SandboxID: o.SandboxID}], now) {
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
		if !exact || left < needed {
			return coverResult{Short: true, ShortKind: sc.Kind, Exact: exact, Own: newCost, Needed: needed, Left: left}
		}
	}
	return coverResult{}
}

// A payer lock is named so no account can carry it: a payer that pays for
// itself would wait for its own account lock twice.
func payerLockName(payerID string) string {
	return "payer:" + payerID
}

func verdictPayerWithLimit(v Verdict, accountID string) string {
	for i := range v.Scopes {
		if v.Scopes[i].Kind == "payer" && v.Scopes[i].LeftMicros != nil {
			return payerOf(v, v.Scopes[i], accountID)
		}
	}
	return ""
}

// An answer that names nobody means that the account pays for itself.
func payerOf(v Verdict, sc Scope, accountID string) string {
	return cmp.Or(sc.ID, v.PayerID, accountID)
}

// insufficientBalance says what is missing. Somebody who may not see the
// payer's money learns what this sandbox alone needs: the rest of the sum is
// what others run on it.
func insufficientBalance(key Key, verdict Verdict, res coverResult) map[string]any {
	switch {
	case !res.Exact:
		return nil
	case res.ShortKind == "payer" && !payerVisible(key, verdict):
		return map[string]any{"needed_micros": res.Own}
	}
	return map[string]any{"needed_micros": res.Needed, "left_micros": res.Left}
}
