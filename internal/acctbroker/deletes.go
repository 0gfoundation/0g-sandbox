package acctbroker

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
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

func validSandboxID(id string) bool {
	if len(id) < 1 || len(id) > 128 || !plainSandboxChar(id[0], false) {
		return false
	}
	for i := 1; i < len(id); i++ {
		if !plainSandboxChar(id[i], true) {
			return false
		}
	}
	return true
}

func plainSandboxChar(c byte, separator bool) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	case separator && (c == '.' || c == '_' || c == '-'):
		return true
	}
	return false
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

func (l *deleteLimiter) acquireUntil(provider string, deadline time.Time) bool {
	l.mu.Lock()
	ch, ok := l.slots[provider]
	if !ok {
		ch = make(chan struct{}, perProviderInflight)
		l.slots[provider] = ch
	}
	l.mu.Unlock()
	for {
		wait := time.Until(deadline)
		if wait <= 0 {
			return false
		}
		select {
		case ch <- struct{}{}:
			return true
		case <-time.After(wait):
			return false
		}
	}
}

func (l *deleteLimiter) release(provider string) {
	l.mu.Lock()
	ch := l.slots[provider]
	l.mu.Unlock()
	<-ch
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
	deadline := b.PassDeadline
	if deadline <= 0 {
		deadline = 50 * time.Second
	}
	passDeadline := time.Now().Add(deadline)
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
		if !b.claimDeleteInflight(row.ID) {
			continue
		}
		if !limiter.acquireUntil(row.ProviderAppID, passDeadline) {
			b.releaseDeleteInflight(row.ID)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer limiter.release(row.ProviderAppID)
			defer b.releaseDeleteInflight(row.ID)
			defer func() {
				if r := recover(); r != nil {
					zap.L().Error("a provider delete worker panicked; the delete is retried on its next schedule",
						zap.Int64("id", row.ID), zap.Any("panic", r))
					attempts := row.Attempts + 1
					if err := b.Store.SaveProviderDeleteAttempt(context.WithoutCancel(ctx), row.ID, attempts,
						b.Now().Unix()+deleteBackoff(attempts)); err != nil {
						zap.L().Warn("could not schedule the next provider delete try", zap.Int64("id", row.ID), zap.Error(err))
					}
					b.alertNow(alert.KindWorkerPanic, "a provider delete worker panicked; the delete was counted as a failed attempt",
						map[string]any{"worker": "provider_delete", "id": row.ID, "panic": fmt.Sprint(r)})
				}
			}()
			b.tryProviderDelete(context.WithoutCancel(ctx), listing, &row, payload)
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(deadline):
		zap.L().Warn("provider delete pass hit its deadline; stragglers continue in the background")
	}
	return nil
}

func (b *Broker) claimDeleteInflight(id int64) bool {
	b.deleteInflightMu.Lock()
	defer b.deleteInflightMu.Unlock()
	if b.deleteInflight == nil {
		b.deleteInflight = map[int64]bool{}
	}
	if b.deleteInflight[id] {
		return false
	}
	b.deleteInflight[id] = true
	return true
}

func (b *Broker) releaseDeleteInflight(id int64) {
	b.deleteInflightMu.Lock()
	defer b.deleteInflightMu.Unlock()
	delete(b.deleteInflight, id)
}

func (b *Broker) sendProviderDelete(ctx context.Context, listing *Listing, sandboxID string, payload []byte) (int, []byte, error) {
	return b.ProviderGateway.Forward(ctx, listing, http.MethodDelete, "/api/sandbox/"+url.PathEscape(sandboxID), nil, payload)
}

func (b *Broker) tryProviderDelete(ctx context.Context, listing *Listing, row *ProviderDelete, payload []byte) {
	saveCtx := context.WithoutCancel(ctx)
	heldBy, err := b.Store.OpenOrderHoldingSandbox(ctx, row.ProviderAppID, row.SandboxID, row.OrderID)
	if err != nil {
		zap.L().Warn("could not check who holds the sandbox of a queued delete; it is retried", zap.Int64("id", row.ID), zap.Error(err))
		return
	}
	if heldBy != "" {
		b.alertNow(alert.KindQueuedDeleteHitsOpenOrder, "a queued delete names a sandbox another open order holds; the row is finished and nothing is sent",
			map[string]any{"order": row.OrderID, "open_order": heldBy, "sandbox": row.SandboxID, "provider": row.ProviderAppID})
		if err := b.Store.FinishProviderDelete(saveCtx, row.ID); err != nil {
			zap.L().Warn("could not finish a queued delete that an open order holds", zap.Int64("id", row.ID), zap.Error(err))
		}
		return
	}
	now := b.Now().Unix()
	status, _, err := b.sendProviderDelete(ctx, listing, row.SandboxID, payload)
	if err == nil && status >= 200 && status < 300 || err == nil && status == http.StatusNotFound {
		if err := b.Store.FinishProviderDelete(saveCtx, row.ID); err != nil {
			zap.L().Warn("could not mark a provider delete done", zap.Int64("id", row.ID), zap.Error(err))
		}
		return
	}
	attempts := row.Attempts + 1
	if b.Now().Sub(time.Unix(row.CreatedAt, 0)) > deleteGiveUpAfter {
		b.alertNow(alert.KindProviderDeleteGaveUp, "provider delete kept failing for 24h; kept listed",
			map[string]any{"order": row.OrderID, "provider": row.ProviderAppID, "sandbox": row.SandboxID})
		if err := b.Store.NotifyProviderDeleteAlerted(saveCtx, row.ID); err != nil {
			zap.L().Warn("could not flag a provider delete as alerted", zap.Int64("id", row.ID), zap.Error(err))
		}
		return
	}
	if err := b.Store.SaveProviderDeleteAttempt(saveCtx, row.ID, attempts, b.Now().Unix()+deleteBackoff(attempts)); err != nil {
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
