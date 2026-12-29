package acctbroker

import (
	"context"
	"net/http"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func (b *Broker) serveAccount(w http.ResponseWriter, r *http.Request) {
	uc, _, ok := b.authenticateUserRoute(w, r, userBodyLimit, "account")
	if !ok {
		return
	}
	if uc.forKey != "" {
		verdict, err := b.verdictOf(r.Context(), uc.key)
		if err != nil {
			writeUserError(w, http.StatusServiceUnavailable, "account_unavailable", nil)
			return
		}
		serve, reason, left, err := b.verdictSeenBy(&waitingSums{ctx: r.Context()}, uc.key, verdict)
		if err != nil {
			writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(writeJSON(http.StatusOK, map[string]any{
			"serve":       serve,
			"reason":      reason,
			"left_micros": left,
		}))
		return
	}
	body, status := b.handleAccount(r.Context(), uc)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

func (b *Broker) handleAccount(ctx context.Context, uc *userContext) ([]byte, int) {
	key := uc.key
	verdict, err := b.verdictOf(ctx, key)
	if err != nil {
		return userErrorBody(http.StatusServiceUnavailable, "account_unavailable", nil), http.StatusServiceUnavailable
	}
	orders, err := b.Store.ListOrdersByAccount(ctx, key.AccountID, OrderOpen)
	if err != nil {
		return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
	}
	windows := map[OrderWindowKey]OrderWindow{}
	if len(orders) > 0 {
		windows, err = b.Store.NewestOrderWindowsByAccount(ctx, key.AccountID)
		if err != nil {
			return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
		}
	}
	now := b.Now().Unix()
	running := int64(0)
	for i := range orders {
		o := &orders[i]
		if orderAtRest(o, windows[OrderWindowKey{ProviderAppID: o.ProviderAppID, SandboxID: o.SandboxID}], now) {
			continue
		}
		running += appauth.HourlyCost(o.CPU, o.MemGB, o.DiskGB, &o.Rate)
	}
	sums := &waitingSums{ctx: ctx}
	balance := b.balanceSeenBy(sums, key, verdict)
	serve, reason, left, err := b.verdictSeenBy(sums, key, verdict)
	if err != nil {
		return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
	}
	monthBegun := b.Now().UTC()
	firstOfMonth := time.Date(monthBegun.Year(), monthBegun.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	today := monthBegun.Format("2006-01-02")
	spendRows, err := b.Store.AccountSpendSince(ctx, key.AccountID, firstOfMonth)
	if err != nil {
		return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
	}
	month := int64(0)
	todayMicros := int64(0)
	for day, micros := range spendRows {
		month += micros
		if day == today {
			todayMicros = micros
		}
	}
	sandboxes, err := b.accountSandboxList(ctx, key, orders)
	if err != nil {
		return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
	}
	more, err := b.sandboxesOfItsUser(ctx, uc)
	if err != nil {
		return userErrorBody(http.StatusInternalServerError, "internal_error", nil), http.StatusInternalServerError
	}
	sandboxes = append(sandboxes, more...)
	body := map[string]any{
		"account_id":            key.AccountID,
		"principal_id":          key.PrincipalID,
		"key_id":                RegisteredKeyID(key.KeyID),
		"key_address":           uc.address,
		"sponsored":             sponsorOf(key.AccountID, verdict) != "",
		"resets_at":             verdict.ResetsAt,
		"key_expires_at":        key.ExpiresAt,
		"serve":                 serve,
		"reason":                reason,
		"balance_micros":        balance,
		"left_micros":           left,
		"open_orders":           len(orders),
		"running_hourly_micros": running,
		"spent":                 map[string]any{"today_micros": todayMicros, "month_micros": month},
		"sandboxes":             sandboxes,
	}
	return writeJSON(http.StatusOK, body), http.StatusOK
}

// payerVisible says whether this key may see the remainder of the scope
// payer of this verdict: an owner of an account that pays for itself, and
// nobody else.
func payerVisible(key Key, v Verdict) bool {
	return key.Role == "owner" && (v.PayerID == "" || v.PayerID == key.AccountID)
}

// balanceSeenBy is what the account holds, the charges that wait here taken off, nil for a key that may not see it.
func (b *Broker) balanceSeenBy(sums *waitingSums, key Key, v Verdict) *int64 {
	if v.LiveMicros == nil || !payerVisible(key, v) {
		return nil
	}
	balance := *v.LiveMicros - b.waitingOf(sums, "payer", key.AccountID)
	return &balance
}

// verdictSeenBy is the verdict on the key's own account as a report would hear it now: what waits is taken off, and
// once that uses up a scope nothing is served, also when the key may not see what that scope had left.
func (b *Broker) verdictSeenBy(sums *waitingSums, key Key, v Verdict) (serve bool, reason string, left *int64, err error) {
	if left, err = b.verdictLeftFor(sums, key, key.AccountID, v); err != nil || !v.Serve {
		return v.Serve, v.Reason, left, err
	}
	reason, used := b.usedUpByWaiting(sums, v.Scopes, v.PayerID, key.AccountID)
	return !used, reason, left, sums.err
}

// verdictLeftFor is the smallest remainder of the verdict's scopes that this
// key may see, what waits for each taken off, nil when none of them has a limit.
func (b *Broker) verdictLeftFor(sums *waitingSums, key Key, accountID string, v Verdict) (*int64, error) {
	var smallest *int64
	for i := range v.Scopes {
		sc := v.Scopes[i]
		if sc.LeftMicros == nil {
			continue
		}
		if sc.Kind == "payer" && !payerVisible(key, v) {
			continue
		}
		after := b.scopeLeftAfterWaiting(sums, sc, v.PayerID, accountID)
		if smallest == nil || after < *smallest {
			smallest = &after
		}
	}
	if sums.err != nil {
		return nil, sums.err
	}
	return smallest, nil
}
