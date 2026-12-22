package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

const listMaxConcurrency = 8

var listCallLimit = 10 * time.Second

func (b *Broker) serveListSandboxes(w http.ResponseWriter, r *http.Request) {
	uc, _, ok := b.authenticate(w, r, userBodyLimit)
	if !ok {
		return
	}
	orders, err := b.Store.ListOrdersByAccount(r.Context(), uc.key.AccountID, OrderOpen)
	if err != nil {
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"account_id": uc.key.AccountID, "principal_id": uc.key.PrincipalID, "key_id": uc.key.KeyID,
	})
	seen := b.sandboxesAtProviders(r.Context(), orders, payload)
	out := make([]map[string]any, 0, len(orders))
	for _, o := range orders {
		sb := seen[o.ProviderAppID][o.SandboxID]
		if sb == nil {
			sb = map[string]any{"state": "unknown"}
		}
		sb["id"], sb["provider_app_id"] = o.SandboxID, o.ProviderAppID
		sb["cpu"], sb["memory"], sb["disk"] = o.CPU, o.MemGB, o.DiskGB
		sb["rate"], sb["hourly_micros"] = o.Rate, appauth.HourlyCost(o.CPU, o.MemGB, o.DiskGB, &o.Rate)
		out = append(out, sb)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(writeJSON(http.StatusOK, out))
}

func (b *Broker) sandboxesAtProviders(ctx context.Context, orders []Order, payload []byte) map[string]map[string]map[string]any {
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
			found, err := b.sandboxesAt(ctx, appID, payload)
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

func (b *Broker) sandboxesAt(ctx context.Context, appID string, payload []byte) (map[string]map[string]any, error) {
	listing, err := b.Store.GetListing(ctx, appID)
	if err != nil {
		return nil, err
	}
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
