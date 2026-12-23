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
	due := pend[:0:0]
	for _, pf := range pend {
		if pf.UpdatedAt <= now.Add(-reaperQuietAfter).Unix() {
			due = append(due, pf)
		}
	}
	deadline := b.PassDeadline
	if deadline <= 0 {
		deadline = 50 * time.Second
	}
	passDeadline := time.Now().Add(deadline)
	groups, order := groupByProvider(due, func(pf PlacingForward) string { return pf.ProviderAppID })
	limiter := b.passLimiter("reaper")
	global := make(chan struct{}, maxPassInflight)
	var wg sync.WaitGroup
	for _, prov := range order {
		wg.Add(1)
		go func(prov string, group []PlacingForward) {
			defer wg.Done()
			b.reapProviderGroup(ctx, limiter, prov, group, global, passDeadline, now)
		}(prov, groups[prov])
	}
	if err := waitPass(ctx, &wg, deadline, "reaper pass hit its deadline; stragglers continue in the background"); err != nil {
		return err
	}
	return b.abandonStuckPlacing(ctx, now)
}

func (b *Broker) abandonStuckPlacing(ctx context.Context, now time.Time) error {
	stuck, err := b.Store.StuckPlacingOrders(ctx, now.Add(-stuckOrderGiveUp).Unix(), now.Unix(), 100)
	if err != nil {
		return err
	}
	saveCtx := context.WithoutCancel(ctx)
	abandoned := 0
	for _, o := range stuck {
		held, err := b.Store.ClaimOrderWork(saveCtx, o.ID, now.Add(orderClaimSpan).Unix(), now.Unix())
		if err != nil || !held {
			continue
		}
		err = b.Store.AbandonPlacing(saveCtx, o.ID, now.Unix())
		b.Store.ReleaseOrderWork(saveCtx, o.ID)
		if err != nil {
			zap.L().Warn("a placing order with no forward was not abandoned", zap.String("order", o.ID), zap.Error(err))
			continue
		}
		abandoned++
	}
	if abandoned > 0 {
		zap.L().Info("reaper pass abandoned placing orders with no forward",
			zap.Int("count", abandoned))
	}
	return nil
}

func (b *Broker) reapProviderGroup(ctx context.Context, limiter *deleteLimiter, prov string, group []PlacingForward, global chan struct{}, passDeadline time.Time, now time.Time) {
	saveCtx := context.WithoutCancel(ctx)
	var wg sync.WaitGroup
	for i := range group {
		pf := group[i]
		listing, err := b.Store.GetListing(saveCtx, pf.ProviderAppID)
		if err != nil {
			continue
		}
		if !limiter.acquireUntil(prov, passDeadline) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer limiter.release(prov)
			if !acquireChanUntil(global, passDeadline) {
				return
			}
			defer func() { <-global }()
			defer func() {
				if r := recover(); r != nil {
					zap.L().Error("a reaper child panicked; the order is retried on its next pass",
						zap.String("order", pf.OrderID), zap.Any("panic", r))
					b.alertNow(alert.KindWorkerPanic, "a reaper child panicked; the order is retried on its next pass",
						map[string]any{"worker": "reaper", "order": pf.OrderID, "panic": fmt.Sprint(r)})
				}
			}()
			b.reapOnePlacing(saveCtx, listing, pf, now)
		}()
	}
	wg.Wait()
}

func (b *Broker) reapOnePlacing(ctx context.Context, listing *Listing, pf PlacingForward, now time.Time) {
	saveCtx := context.WithoutCancel(ctx)
	held, err := b.Store.ClaimOrderWork(saveCtx, pf.OrderID, now.Add(orderClaimSpan).Unix(), now.Unix())
	if err != nil || !held {
		return
	}
	order, err := b.Store.GetOrder(saveCtx, pf.OrderID)
	if err != nil || order.State != OrderPlacing {
		b.Store.ReleaseOrderWork(saveCtx, pf.OrderID)
		return
	}
	if order.CreatedAt > 0 && now.Sub(time.Unix(order.CreatedAt, 0)) > stuckOrderGiveUp {
		b.alertNow(alert.KindStuckOrderGiveUp, "a placing order is given up after 30 minutes of reaping",
			map[string]any{"order": pf.OrderID, "provider": pf.ProviderAppID})
		b.abandonPlacing(saveCtx, pf.OrderID, now)
		return
	}
	// The body carries the customer's env, so it is not repeated to a provider that
	// may get no new order. The order is given up in time, and the sandbox, if there
	// is one, is deleted when it is reported.
	if listing.State != ListingListed {
		b.retryPlacingForward(saveCtx, pf)
		return
	}
	status, respBody, err := b.ProviderGateway.Forward(ctx, listing, http.MethodPost, "/api/sandbox", pf.ForwardBody, pf.Payload)
	if err != nil {
		b.retryPlacingForward(saveCtx, pf)
		return
	}
	var pr struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	json.Unmarshal(respBody, &pr)
	defer b.Store.ReleaseOrderWork(saveCtx, pf.OrderID)
	switch {
	case status >= 200 && status < 300 && !validSandboxID(pr.ID):
		b.Store.SavePlacingForward(saveCtx, pf.OrderID, pf.ProviderAppID, pf.ForwardBody, pf.Payload, b.Now().Add(deleteRetrySamePeriod).Unix())
	case status >= 200 && status < 300 && pr.ID != "":
		fresh, err := b.Store.GetOrder(saveCtx, pf.OrderID)
		if err != nil {
			return
		}
		if fresh.SandboxID == pr.ID {
			return
		}
		if fresh.State == OrderPlacing {
			if err := b.Store.AbandonPlacingWithDelete(saveCtx, pf.OrderID, now.Unix(), pf.ProviderAppID, pr.ID, pf.Payload); err != nil {
				zap.L().Warn("reaper could not abandon order and queue its delete", zap.String("order", pf.OrderID), zap.Error(err))
			}
		} else if err := b.Store.EnqueueProviderDelete(saveCtx, pf.OrderID, pf.ProviderAppID, pr.ID, pf.Payload, now.Unix()); err != nil {
			zap.L().Warn("reaper could not queue the delete of a foreign sandbox", zap.String("order", pf.OrderID), zap.String("sandbox", pr.ID), zap.Error(err))
		}
	case (status >= 200 && status < 300 && pr.ID == "") || retryableReapAnswer(status, pr.Error):
		b.Store.SavePlacingForward(saveCtx, pf.OrderID, pf.ProviderAppID, pf.ForwardBody, pf.Payload, b.Now().Add(deleteRetrySamePeriod).Unix())
	default:
		b.abandonPlacing(saveCtx, pf.OrderID, now)
	}
}

func retryableReapAnswer(status int, errorCode string) bool {
	if status < 400 || status >= 500 {
		return true
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout,
		http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	if status == http.StatusConflict {
		return errorCode == "order_in_progress"
	}
	return false
}

func (b *Broker) retryPlacingForward(saveCtx context.Context, pf PlacingForward) {
	b.Store.SavePlacingForward(saveCtx, pf.OrderID, pf.ProviderAppID, pf.ForwardBody, pf.Payload, b.Now().Add(deleteRetrySamePeriod).Unix())
	b.Store.ReleaseOrderWork(saveCtx, pf.OrderID)
}

func (b *Broker) abandonPlacing(ctx context.Context, orderID string, now time.Time) {
	if err := b.Store.AbandonPlacing(ctx, orderID, now.Unix()); err != nil {
		zap.L().Warn("reaper could not abandon order", zap.String("order", orderID), zap.Error(err))
	}
	b.Store.ReleaseOrderWork(ctx, orderID)
}
