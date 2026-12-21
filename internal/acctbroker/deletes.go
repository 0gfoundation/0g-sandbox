package acctbroker

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
)

const (
	deleteMaxBackoff      = 30 * time.Minute
	deleteBaseBackoff     = time.Minute
	deleteGiveUpAfter     = 24 * time.Hour
	deleteRetrySamePeriod = time.Minute
	perProviderInflight   = 4
	stuckOrderGiveUp      = 30 * time.Minute
)

type deleteLimiter struct {
	mu    sync.Mutex
	slots map[string]chan struct{}
}

func newDeleteLimiter() *deleteLimiter {
	return &deleteLimiter{slots: map[string]chan struct{}{}}
}

func (l *deleteLimiter) acquire(provider string) {
	l.mu.Lock()
	ch, ok := l.slots[provider]
	if !ok {
		ch = make(chan struct{}, perProviderInflight)
		l.slots[provider] = ch
	}
	l.mu.Unlock()
	ch <- struct{}{}
}

func (l *deleteLimiter) release(provider string) {
	l.mu.Lock()
	ch := l.slots[provider]
	l.mu.Unlock()
	<-ch
}

func (b *Broker) enqueueDelete(ctx context.Context, orderID, providerAppID, sandboxID string, payload []byte) {
	if sandboxID == "" {
		return
	}
	if err := b.Store.EnqueueProviderDelete(ctx, orderID, providerAppID, sandboxID, payload, b.Now().Unix()); err != nil {
		zap.L().Error("could not queue a provider delete",
			zap.String("order", orderID), zap.String("sandbox", sandboxID), zap.Error(err))
	}
}

func deleteBackoff(attempts int64) int64 {
	d := deleteBaseBackoff
	for i := int64(1); i < attempts && d < deleteMaxBackoff; i++ {
		d *= 2
	}
	if d > deleteMaxBackoff {
		d = deleteMaxBackoff
	}
	return int64(d / time.Second)
}

func (b *Broker) ProcessProviderDeletes(ctx context.Context) error {
	now := b.Now().Unix()
	rows, err := b.Store.DueProviderDeletes(ctx, now)
	if err != nil {
		return err
	}
	limiter := newDeleteLimiter()
	var wg sync.WaitGroup
	for i := range rows {
		row := rows[i]
		listing, err := b.Store.GetListing(ctx, row.ProviderAppID)
		if err != nil {
			continue
		}
		payload, err := b.Store.ProviderDeletePayload(ctx, row.ID)
		if err != nil {
			continue
		}
		limiter.acquire(row.ProviderAppID)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer limiter.release(row.ProviderAppID)
			b.tryProviderDelete(ctx, listing, &row, payload)
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	deadline := b.PassDeadline
	if deadline <= 0 {
		deadline = 50 * time.Second
	}
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(deadline):
		zap.L().Warn("provider delete pass hit its deadline; stragglers continue in the background")
	}
	return nil
}

func (b *Broker) tryProviderDelete(ctx context.Context, listing *Listing, row *ProviderDelete, payload []byte) {
	now := b.Now().Unix()
	status, _, err := b.ProviderGateway.Forward(ctx, listing, http.MethodDelete, "/api/sandbox/"+row.SandboxID, nil, payload)
	if err == nil && status >= 200 && status < 300 || err == nil && status == http.StatusNotFound {
		if err := b.Store.FinishProviderDelete(ctx, row.ID); err != nil {
			zap.L().Warn("could not mark a provider delete done", zap.Int64("id", row.ID), zap.Error(err))
		}
		return
	}
	attempts := row.Attempts + 1
	if b.Now().Sub(time.Unix(row.CreatedAt, 0)) > deleteGiveUpAfter {
		b.alertNow(alert.KindProviderDeleteGaveUp, "provider delete kept failing for 24h; kept listed",
			map[string]any{"order": row.OrderID, "provider": row.ProviderAppID, "sandbox": row.SandboxID})
		if err := b.Store.NotifyProviderDeleteAlerted(ctx, row.ID); err != nil {
			zap.L().Warn("could not flag a provider delete as alerted", zap.Int64("id", row.ID), zap.Error(err))
		}
		return
	}
	if err := b.Store.SaveProviderDeleteAttempt(ctx, row.ID, attempts, b.Now().Unix()+deleteBackoff(attempts)); err != nil {
		zap.L().Warn("could not schedule the next provider delete try", zap.Int64("id", row.ID), zap.Error(err))
	}
	_ = now
}

func (b *Broker) alertNow(kind alert.Kind, message string, details map[string]any) {
	if b.Alerter == nil {
		zap.L().Warn("no alerter configured", zap.String("kind", string(kind)), zap.String("message", message))
		return
	}
	b.Alerter.Notify(context.Background(), kind, alert.SeverityCritical, message, details)
}

func (b *Broker) alertWarn(kind alert.Kind, message string, details map[string]any) {
	if b.Alerter == nil {
		zap.L().Warn("no alerter configured", zap.String("kind", string(kind)), zap.String("message", message))
		return
	}
	b.Alerter.Notify(context.Background(), kind, alert.SeverityWarning, message, details)
}
