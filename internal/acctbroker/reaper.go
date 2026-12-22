package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"

	"go.uber.org/zap"
)

func (b *Broker) ReapPlacingOrders(ctx context.Context) error {
	if err := b.Store.SweepStrayPlacingForwards(ctx); err != nil {
		return err
	}
	pend, err := b.Store.ListPlacingForwards(ctx)
	if err != nil {
		return err
	}
	now := b.Now()
	limiter := newDeleteLimiter()
	var wg sync.WaitGroup
	for _, pf := range pend {
		pf := pf
		if pf.UpdatedAt > now.Add(-reaperQuietAfter).Unix() {
			continue
		}
		listing, err := b.Store.GetListing(ctx, pf.ProviderAppID)
		if err != nil {
			continue
		}
		limiter.acquire(pf.ProviderAppID)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer limiter.release(pf.ProviderAppID)
			defer func() {
				if r := recover(); r != nil {
					zap.L().Error("a reaper child panicked; the order is retried on its next pass",
						zap.String("order", pf.OrderID), zap.Any("panic", r))
					b.alertNow(alert.KindWorkerPanic, "a reaper child panicked; the order is retried on its next pass",
						map[string]any{"worker": "reaper", "order": pf.OrderID, "panic": fmt.Sprint(r)})
				}
			}()
			b.reapOnePlacing(ctx, listing, pf, now)
		}()
	}
	wg.Wait()
	return nil
}

func (b *Broker) reapOnePlacing(ctx context.Context, listing *Listing, pf PlacingForward, now time.Time) {
	held, err := b.Store.ClaimOrderWork(ctx, pf.OrderID, now.Add(orderClaimSpan).Unix(), now.Unix())
	if err != nil || !held {
		return
	}
	order, err := b.Store.GetOrder(ctx, pf.OrderID)
	if err != nil || order.State != OrderPlacing {
		b.Store.ReleaseOrderWork(ctx, pf.OrderID)
		return
	}
	if order.CreatedAt > 0 && now.Sub(time.Unix(order.CreatedAt, 0)) > stuckOrderGiveUp {
		b.alertNow(alert.KindStuckOrderGiveUp, "a placing order is given up after 30 minutes of reaping",
			map[string]any{"order": pf.OrderID, "provider": pf.ProviderAppID})
		b.abandonPlacing(ctx, pf.OrderID, now)
		return
	}
	status, respBody, err := b.ProviderGateway.Forward(ctx, listing, http.MethodPost, "/api/sandbox", pf.ForwardBody, pf.Payload)
	if err != nil {
		b.Store.SavePlacingForward(ctx, pf.OrderID, pf.ProviderAppID, pf.ForwardBody, pf.Payload, b.Now().Add(deleteRetrySamePeriod).Unix())
		b.Store.ReleaseOrderWork(ctx, pf.OrderID)
		return
	}
	if status == http.StatusInternalServerError || status == http.StatusUnauthorized ||
		status == http.StatusForbidden || status == http.StatusServiceUnavailable {
		b.Store.SavePlacingForward(ctx, pf.OrderID, pf.ProviderAppID, pf.ForwardBody, pf.Payload, b.Now().Add(deleteRetrySamePeriod).Unix())
		b.Store.ReleaseOrderWork(ctx, pf.OrderID)
		return
	}
	var pr struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	json.Unmarshal(respBody, &pr)
	switch {
	case status == http.StatusOK && pr.ID != "":
		if err := b.Store.AbandonPlacingWithDelete(ctx, pf.OrderID, now.Unix(), pf.ProviderAppID, pr.ID, pf.Payload); err != nil {
			zap.L().Warn("reaper could not abandon order and queue its delete", zap.String("order", pf.OrderID), zap.Error(err))
			b.Store.ReleaseOrderWork(ctx, pf.OrderID)
			return
		}
	case status == http.StatusNotFound:
		b.abandonPlacing(ctx, pf.OrderID, now)
	case status == http.StatusConflict && pr.Error == "order_closed":
		b.abandonPlacing(ctx, pf.OrderID, now)
	case status == http.StatusConflict && (pr.Error == "order_in_progress" || pr.Error == "rate_mismatch"):
		b.Store.SavePlacingForward(ctx, pf.OrderID, pf.ProviderAppID, pf.ForwardBody, pf.Payload, b.Now().Add(deleteRetrySamePeriod).Unix())
		b.Store.ReleaseOrderWork(ctx, pf.OrderID)
	}
}

func (b *Broker) abandonPlacing(ctx context.Context, orderID string, now time.Time) {
	if err := b.Store.AbandonPlacing(ctx, orderID, now.Unix()); err != nil {
		zap.L().Warn("reaper could not abandon order", zap.String("order", orderID), zap.Error(err))
	}
	b.Store.ReleaseOrderWork(ctx, orderID)
}
