package accounthttp

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

type wireUsageItem struct {
	EventID        string `json:"event_id"`
	WindowStart    int64  `json:"window_start"`
	WindowEnd      int64  `json:"window_end"`
	AccountID      string `json:"account_id"`
	PrincipalID    string `json:"principal_id"`
	KeyID          string `json:"key_id"`
	SKU            string `json:"sku"`
	Unit           string `json:"unit"`
	QuantityMicros int64  `json:"quantity_micros"`
	RateMicros     int64  `json:"rate_micros"`
	AmountMicros   int64  `json:"amount_micros"`
	ProviderID     string `json:"provider_id"`
	ProviderMicros int64  `json:"provider_micros"`
	Resource       string `json:"resource"`
}

type wireOutcome struct {
	EventID string `json:"event_id"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

const maxItemsPerReport = 1000

func (c *Client) ReportUsage(ctx context.Context, items []acctbroker.UsageItemReport) (
	[]acctbroker.ItemOutcome, []acctbroker.Verdict, error) {
	if len(items) == 0 {
		return nil, nil, nil
	}
	if len(items) > maxItemsPerReport {
		return nil, nil, fmt.Errorf("accounthttp: a usage report of %d items is over the service's %d",
			len(items), maxItemsPerReport)
	}
	wire := make([]wireUsageItem, len(items))
	for i, it := range items {
		wire[i] = wireUsageItem{
			EventID:        it.EventID,
			WindowStart:    it.WindowStart,
			WindowEnd:      it.WindowEnd,
			AccountID:      it.AccountID,
			PrincipalID:    it.PrincipalID,
			KeyID:          acctbroker.RegisteredKeyID(it.KeyID),
			SKU:            it.SKU,
			Unit:           it.Unit,
			QuantityMicros: it.QuantityMicros,
			RateMicros:     it.RateMicros,
			AmountMicros:   it.AmountMicros,
			ProviderID:     it.ProviderID,
			ProviderMicros: it.ProviderMicros,
			Resource:       it.Resource,
		}
	}
	body := struct {
		Items []wireUsageItem `json:"items"`
	}{Items: wire}
	var a struct {
		Outcomes []wireOutcome `json:"outcomes"`
		Verdicts []wireVerdict `json:"verdicts"`
		Cursor   int64         `json:"cursor"`
	}
	if err := c.call(ctx, http.MethodPost, "/v1/usage", nil, body, &a); err != nil {
		return nil, nil, err
	}
	if err := matchOutcomes("/v1/usage", items, a.Outcomes); err != nil {
		return nil, nil, err
	}
	outcomes := make([]acctbroker.ItemOutcome, len(a.Outcomes))
	for i, o := range a.Outcomes {
		outcomes[i] = acctbroker.ItemOutcome{EventID: o.EventID, Outcome: o.Outcome, Reason: o.Reason}
	}
	verdicts := make([]acctbroker.Verdict, 0, len(a.Verdicts))
	for _, v := range a.Verdicts {
		if v.Error != "" || !v.known() {
			continue
		}
		verdicts = append(verdicts, mapVerdict(v, a.Cursor))
		if v.KeyID == "" {
			for _, keyID := range walletKeysOf(items, v) {
				v.KeyID = keyID
				verdicts = append(verdicts, mapVerdict(v, a.Cursor))
			}
		}
	}
	return outcomes, verdicts, nil
}

// walletKeysOf are the wallets among a report's payers that a verdict without a key speaks of.
func walletKeysOf(items []acctbroker.UsageItemReport, v wireVerdict) []string {
	var out []string
	for _, it := range items {
		if it.AccountID == v.AccountID && it.PrincipalID == v.PrincipalID && acctbroker.IsWalletKeyID(it.KeyID) &&
			!slices.Contains(out, it.KeyID) {
			out = append(out, it.KeyID)
		}
	}
	return out
}

func matchOutcomes(route string, items []acctbroker.UsageItemReport, outcomes []wireOutcome) error {
	if len(outcomes) != len(items) {
		return fmt.Errorf("%w: %s answered %d outcomes for %d items",
			ErrMalformedAnswer, route, len(outcomes), len(items))
	}
	for i, o := range outcomes {
		if !strings.EqualFold(o.EventID, items[i].EventID) {
			return fmt.Errorf("%w: %s answered the outcome at index %d under another event id",
				ErrMalformedAnswer, route, i)
		}
	}
	return nil
}
