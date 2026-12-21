package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"go.uber.org/zap"
)

func (b *Broker) ReapPlacingOrders(ctx context.Context) error {
	pend, err := b.Store.ListPlacingForwards(ctx)
	if err != nil {
		return err
	}
	now := b.Now()
	for _, pf := range pend {
		if pf.UpdatedAt > now.Add(-60*time.Second).Unix() {
			continue
		}
		listing, err := b.Store.GetListing(ctx, pf.ProviderAppID)
		if err != nil {
			continue
		}
		status, respBody, err := b.ProviderGateway.Forward(ctx, listing, http.MethodPost, "/api/sandbox", pf.ForwardBody, pf.Payload)
		if err != nil || status == http.StatusServiceUnavailable || (status == http.StatusConflict && isRateMismatch(respBody)) {
			continue
		}
		var pr struct {
			ID    string `json:"id"`
			Error string `json:"error"`
		}
		json.Unmarshal(respBody, &pr)
		ahead := false
		switch {
		case status == http.StatusOK && pr.ID != "":
			b.ProviderGateway.Forward(ctx, listing, http.MethodDelete, "/api/sandbox/"+pr.ID, nil, pf.Payload)
		case status == http.StatusConflict && pr.Error == "order_in_progress":
			ahead = true
		}
		if !ahead {
			if err := b.Store.SetOrderForward(ctx, pf.OrderID, OrderAbandoned, now.Unix()); err != nil {
				zap.L().Warn("reaper could not abandon order", zap.String("order", pf.OrderID), zap.Error(err))
			}
			if err := b.Store.DeletePlacingForward(ctx, pf.OrderID); err != nil {
				return err
			}
		}
	}
	return nil
}
