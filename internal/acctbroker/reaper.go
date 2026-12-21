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
		held, err := b.Store.ClaimOrderWork(ctx, pf.OrderID, now.Add(2*time.Minute).Unix(), now.Unix())
		if err != nil || !held {
			continue
		}
		order, err := b.Store.GetOrder(ctx, pf.OrderID)
		if err != nil || order.State != OrderPlacing {
			b.Store.ReleaseOrderWork(ctx, pf.OrderID)
			continue
		}
		if order.CreatedAt > 0 && now.Sub(time.Unix(order.CreatedAt, 0)) > 30*time.Minute {
			zap.L().Warn("reaper gives a stuck order up after 30 minutes", zap.String("order", pf.OrderID))
			b.abandonPlacing(ctx, pf.OrderID, now)
			continue
		}
		listing, err := b.Store.GetListing(ctx, pf.ProviderAppID)
		if err != nil {
			b.Store.ReleaseOrderWork(ctx, pf.OrderID)
			continue
		}
		status, respBody, err := b.ProviderGateway.Forward(ctx, listing, http.MethodPost, "/api/sandbox", pf.ForwardBody, pf.Payload)
		if err != nil {
			b.Store.ReleaseOrderWork(ctx, pf.OrderID)
			continue
		}
		if status == http.StatusInternalServerError || status == http.StatusUnauthorized ||
			status == http.StatusForbidden || status == http.StatusServiceUnavailable {
			b.Store.ReleaseOrderWork(ctx, pf.OrderID)
			continue
		}
		var pr struct {
			ID    string `json:"id"`
			Error string `json:"error"`
		}
		json.Unmarshal(respBody, &pr)
		switch {
		case status == http.StatusOK && pr.ID != "":
			b.ProviderGateway.Forward(ctx, listing, http.MethodDelete, "/api/sandbox/"+pr.ID, nil, pf.Payload)
			b.abandonPlacing(ctx, pf.OrderID, now)
		case status == http.StatusNotFound:
			b.abandonPlacing(ctx, pf.OrderID, now)
		case status == http.StatusConflict && pr.Error == "order_closed":
			b.abandonPlacing(ctx, pf.OrderID, now)
		}
		if status == http.StatusConflict && pr.Error == "order_in_progress" {
			b.Store.SavePlacingForward(ctx, pf.OrderID, pf.ProviderAppID, pf.ForwardBody, pf.Payload, now.Unix())
			b.Store.ReleaseOrderWork(ctx, pf.OrderID)
		}
		if status == http.StatusConflict && pr.Error == "rate_mismatch" {
			b.Store.SavePlacingForward(ctx, pf.OrderID, pf.ProviderAppID, pf.ForwardBody, pf.Payload, now.Unix())
			b.Store.ReleaseOrderWork(ctx, pf.OrderID)
		}
	}
	return nil
}

func (b *Broker) abandonPlacing(ctx context.Context, orderID string, now time.Time) {
	if err := b.Store.SetOrderForward(ctx, orderID, OrderAbandoned, now.Unix()); err != nil {
		zap.L().Warn("reaper could not abandon order", zap.String("order", orderID), zap.Error(err))
	}
	if err := b.Store.DeletePlacingForward(ctx, orderID); err != nil {
		zap.L().Warn("reaper could not drop the placing forward", zap.String("order", orderID), zap.Error(err))
	}
	b.Store.ReleaseOrderWork(ctx, orderID)
}
