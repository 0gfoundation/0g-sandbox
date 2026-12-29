package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

const listMaxConcurrency = 8

var listCallLimit = 10 * time.Second

func (b *Broker) serveListSandboxes(w http.ResponseWriter, r *http.Request) {
	uc, _, ok := b.authenticateUserRoute(w, r, userBodyLimit, "list")
	if !ok {
		return
	}
	var out []map[string]any
	var err error
	if uc.forKey != "" {
		out, err = b.granteeSandboxList(r.Context(), uc.orderer, uc.forKey)
	} else {
		out, err = b.accountSandboxList(r.Context(), uc.key, nil)
		if err == nil {
			var more []map[string]any
			more, err = b.sandboxesOfItsUser(r.Context(), uc)
			out = append(out, more...)
		}
	}
	if errors.Is(err, errGranteeOffTheList) {
		granteeNotAllowed().write(w)
		return
	}
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(writeJSON(http.StatusOK, out))
}

// sandboxesOfItsUser are those that the wallet still pays for from its user's own account although a registered key pays
// for what it signs now. When it cannot be said whose the wallet is, they are left out.
func (b *Broker) sandboxesOfItsUser(ctx context.Context, uc *userContext) ([]map[string]any, error) {
	orders, user, err := b.ordersOfItsUser(ctx, uc, true, func(Order) bool { return true })
	if errors.Is(err, errKeyMarkUnwritten) {
		return nil, err
	}
	if err != nil {
		zap.L().Warn("the list leaves out what a wallet ordered before it was a key", zap.String("address", uc.address), zap.Error(err))
		return nil, nil
	}
	if len(orders) == 0 {
		return nil, nil
	}
	out, err := b.accountSandboxList(ctx, user, orders)
	if err != nil {
		zap.L().Error("could not list what a wallet ordered before it was a key", zap.String("address", uc.address), zap.Error(err))
	}
	for _, sb := range out {
		sb["account_id"] = user.AccountID
	}
	return out, nil
}

var errGranteeOffTheList = errors.New("acctbroker: the app is not among those a key may allow")

func orderGroup(o Order) string {
	return o.ProviderAppID + "/" + o.AccountID + "/" + o.PrincipalID + "/" + o.KeyID
}

// listEntry is an open order as its provider describes the sandbox now, nil
// when the provider did not.
func listEntry(o Order, sb map[string]any) map[string]any {
	if sb == nil {
		sb = map[string]any{"state": "unknown"}
	}
	sb["id"], sb["provider_app_id"], sb["ordered_at"] = o.SandboxID, o.ProviderAppID, o.CreatedAt
	sb["cpu"], sb["memory"], sb["disk"] = o.CPU, o.MemGB, o.DiskGB
	sb["rate"], sb["hourly_micros"] = o.Rate, appauth.HourlyCost(o.CPU, o.MemGB, o.DiskGB, &o.Rate)
	sb["stopped_hourly_micros"] = appauth.StoppedHourlyCost(o.CPU, o.MemGB, o.DiskGB, &o.Rate)
	if stopInForce(&o) {
		sb["stop_asked_at"], sb["run_charged_until"] = o.StopAskedAt, stopCountsFrom(&o)
	}
	if o.StopReason != "" {
		sb["stop_reason"] = o.StopReason
	}
	if o.OrderedByApp != "" {
		sb["ordered_by"] = o.OrderedByApp
	}
	return sb
}

func (b *Broker) granteeSandboxList(ctx context.Context, caller, forKey string) ([]map[string]any, error) {
	orders, err := b.Store.OpenOrdersFor(ctx, caller, forKey)
	if err != nil || len(orders) == 0 {
		return []map[string]any{}, err
	}
	// To an app an empty list would mean that everything is gone.
	if slices.ContainsFunc(orders, func(o Order) bool { return !slices.Contains(b.granteeApps, o.OrderedByApp) }) {
		return nil, errGranteeOffTheList
	}
	listings, err := b.Store.ListBriefListings(ctx)
	if err != nil {
		return nil, err
	}
	byApp := make(map[string]*Listing, len(listings))
	for i := range listings {
		byApp[listings[i].AppID] = &listings[i]
	}
	groupOrders := map[string][]Order{}
	for _, o := range orders {
		groupOrders[orderGroup(o)] = append(groupOrders[orderGroup(o)], o)
	}
	seen := map[string]map[string]map[string]any{}
	gctx, cancel := context.WithTimeout(ctx, listCallLimit)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, listMaxConcurrency)
	for group, gorders := range groupOrders {
		o := gorders[0]
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-gctx.Done():
				return
			}
			listing, ok := byApp[o.ProviderAppID]
			if !ok {
				zap.L().Warn("a provider of an open order has no listing", zap.String("app", o.ProviderAppID))
				return
			}
			payload, _ := json.Marshal(map[string]any{
				"account_id": o.AccountID, "principal_id": o.PrincipalID, "key_id": o.KeyID,
			})
			found, err := b.sandboxesAt(gctx, listing, payload)
			if err != nil {
				zap.L().Warn("a provider did not list an account's sandboxes", zap.String("app", o.ProviderAppID), zap.Error(err))
				return
			}
			mu.Lock()
			defer mu.Unlock()
			seen[group] = found
		}()
	}
	wg.Wait()
	out := make([]map[string]any, 0, len(orders))
	for _, o := range orders {
		out = append(out, listEntry(o, seen[orderGroup(o)][o.SandboxID]))
	}
	return out, nil
}

// accountSandboxList builds what both GET /api/sandbox and GET /v1/account
// show: one entry per open order, as its provider describes it now. Orders
// may come from a caller that already read them.
func (b *Broker) accountSandboxList(ctx context.Context, key Key, orders []Order) ([]map[string]any, error) {
	var err error
	if orders == nil {
		orders, err = b.Store.ListOrdersByAccount(ctx, key.AccountID, OrderOpen)
		if err != nil {
			return nil, err
		}
	}
	listings, err := b.Store.ListBriefListings(ctx)
	if err != nil {
		return nil, err
	}
	byApp := make(map[string]*Listing, len(listings))
	for i := range listings {
		byApp[listings[i].AppID] = &listings[i]
	}
	payload, _ := json.Marshal(map[string]any{
		"account_id": key.AccountID, "principal_id": key.PrincipalID, "key_id": key.KeyID,
	})
	seen := b.sandboxesAtProviders(ctx, orders, byApp, payload)
	out := make([]map[string]any, 0, len(orders))
	for _, o := range orders {
		out = append(out, listEntry(o, seen[o.ProviderAppID][o.SandboxID]))
	}
	return out, nil
}

func (b *Broker) sandboxesAtProviders(ctx context.Context, orders []Order, byApp map[string]*Listing, payload []byte) map[string]map[string]map[string]any {
	ctx, cancel := context.WithTimeout(ctx, listCallLimit)
	defer cancel()
	providers := map[string]bool{}
	for _, o := range orders {
		providers[o.ProviderAppID] = true
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	seen := map[string]map[string]map[string]any{}
	sem := make(chan struct{}, listMaxConcurrency)
	for appID := range providers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			listing, ok := byApp[appID]
			if !ok {
				zap.L().Warn("a provider of an open order has no listing", zap.String("app", appID))
				return
			}
			found, err := b.sandboxesAt(ctx, listing, payload)
			if err != nil {
				zap.L().Warn("a provider did not list an account's sandboxes", zap.String("app", appID), zap.Error(err))
				return
			}
			mu.Lock()
			defer mu.Unlock()
			seen[appID] = found
		}()
	}
	wg.Wait()
	return seen
}

func (b *Broker) sandboxesAt(ctx context.Context, listing *Listing, payload []byte) (map[string]map[string]any, error) {
	status, body, err := b.ProviderGateway.Forward(ctx, listing, http.MethodGet, "/api/sandbox", nil, payload)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("status %d", status)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, err
	}
	found := map[string]map[string]any{}
	for _, item := range items {
		fields := sandboxFields(item)
		if id, _ := fields["id"].(string); id != "" {
			found[id] = fields
		}
	}
	return found, nil
}
