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
		verdict, err := b.Accounts.Verdict(r.Context(), uc.key.AccountID, uc.key.PrincipalID, uc.key.KeyID)
		if err != nil {
			writeUserError(w, http.StatusServiceUnavailable, "account_unavailable", nil)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(writeJSON(http.StatusOK, map[string]any{
			"serve":       verdict.Serve,
			"reason":      verdict.Reason,
			"left_micros": verdictLeft(verdict),
		}))
		return
	}
	body, status := b.handleAccount(r.Context(), uc.key)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

func (b *Broker) handleAccount(ctx context.Context, key Key) ([]byte, int) {
	verdict, err := b.Accounts.Verdict(ctx, key.AccountID, key.PrincipalID, key.KeyID)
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
		key := OrderWindowKey{ProviderAppID: o.ProviderAppID, SandboxID: o.SandboxID}
		if stopInForce(o) {
			continue
		}
		if w, ok := windows[key]; ok && orderAtRest(o, w, now) {
			continue
		}
		running += appauth.HourlyCost(o.CPU, o.MemGB, o.DiskGB, &o.Rate)
	}
	left := verdictLeft(verdict)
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
	body := map[string]any{
		"account_id":            key.AccountID,
		"principal_id":          key.PrincipalID,
		"key_id":                key.KeyID,
		"key_expires_at":        key.ExpiresAt,
		"serve":                 verdict.Serve,
		"reason":                verdict.Reason,
		"left_micros":           left,
		"open_orders":           len(orders),
		"running_hourly_micros": running,
		"spent":                 map[string]any{"today_micros": todayMicros, "month_micros": month},
		"sandboxes":             sandboxes,
	}
	return writeJSON(http.StatusOK, body), http.StatusOK
}

func verdictLeft(v Verdict) *int64 {
	var smallest *int64
	for i := range v.Scopes {
		if v.Scopes[i].LeftMicros == nil {
			continue
		}
		if smallest == nil || *v.Scopes[i].LeftMicros < *smallest {
			left := *v.Scopes[i].LeftMicros
			smallest = &left
		}
	}
	return smallest
}
