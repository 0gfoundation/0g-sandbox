package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
)

var (
	feedPauseOnEmpty    = time.Second
	feedFirstRetry      = time.Second
	feedRetryMax        = 30 * time.Second
	feedCallTimeout     = 40 * time.Second
	feedReadBudget      = 60 * time.Second
	feedFailsAlertAfter = 5 * time.Minute
	feedFailsAlertEvery = time.Hour
)

// TurnTracker lets a shutdown wait for what is being written.
type TurnTracker interface {
	Begin() bool
	End()
}

type feedAnswer struct {
	events []AccountEvent
	next   string
	err    error
}

var errFeedStopped = errors.New("acctbroker: the feed is not followed any more")

// PollFeed asks the feed once.
func (b *Broker) PollFeed(ctx context.Context) error {
	_, err := b.feedTurn(ctx, nil)
	return err
}

// feedTurn says whether the place has moved.
func (b *Broker) feedTurn(ctx context.Context, tracked TurnTracker) (moved bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			zap.L().Error("a feed turn panicked", zap.Any("panic", r))
			err = fmt.Errorf("a feed turn panicked: %v", r)
		}
	}()
	place, err := b.Store.FeedCursor(ctx)
	if err != nil {
		return false, err
	}
	answer := b.askFeed(ctx, place)
	lost := errors.Is(answer.err, ErrFeedGone)
	if answer.err != nil && !lost {
		return false, answer.err
	}
	if tracked != nil {
		if !tracked.Begin() {
			return false, errFeedStopped
		}
		defer tracked.End()
	}
	if lost || len(answer.events) > 0 {
		named, err := b.Store.MoveFeedCursor(ctx, place, answer.next, b.Now().Unix(), lost, answer.events)
		if err != nil {
			return false, err
		}
		readCtx, cancel := context.WithTimeout(ctx, feedReadBudget)
		b.readPayers(readCtx, named, func(p payer, err error) {
			if err != nil {
				zap.L().Warn("the feed could not read a named payer",
					zap.String("account", p.account), zap.String("key", p.key), zap.Error(err))
			}
		})
		cancel()
		return answer.next != place, nil
	}
	if answer.next == "" || answer.next == place {
		return false, nil
	}
	return true, b.Store.SetFeedCursor(ctx, answer.next)
}

// askFeed ends with ctx even when the client does not.
func (b *Broker) askFeed(ctx context.Context, place string) feedAnswer {
	callCtx, cancel := context.WithTimeout(ctx, feedCallTimeout)
	defer cancel()
	got := make(chan feedAnswer, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				got <- feedAnswer{err: fmt.Errorf("the feed call panicked: %v", r)}
			}
		}()
		events, next, err := b.Accounts.Feed(callCtx, place)
		got <- feedAnswer{events, next, err}
	}()
	select {
	case a := <-got:
		return a
	case <-ctx.Done():
		return feedAnswer{err: ctx.Err()}
	}
}

// handleAccountEvents marks the payers the events name, then reads them, as a feed turn does for its
// events when the place does not move.
func (b *Broker) handleAccountEvents(ctx context.Context, events []AccountEvent) error {
	named, err := b.Store.MoveFeedCursor(ctx, "", "", b.Now().Unix(), false, events)
	if err != nil {
		return err
	}
	b.readPayers(ctx, named, func(p payer, err error) {
		if err != nil {
			zap.L().Warn("an event's payer could not be read",
				zap.String("account", p.account), zap.String("key", p.key), zap.Error(err))
		}
	})
	return nil
}

func eventNamesPayer(ev AccountEvent, p payer) bool {
	switch ev.Type {
	case "key":
		return ev.KeyID != "" && p.key == ev.KeyID
	case "principal":
		return ev.PrincipalID != "" && p.principal == ev.PrincipalID
	case "account", "suspension":
		return ev.AccountID != "" && p.account == ev.AccountID
	case "verdict":
		return ev.AccountID != "" && p.account == ev.AccountID &&
			(ev.PrincipalID == "" || p.principal == ev.PrincipalID) &&
			(ev.KeyID == "" || p.key == ev.KeyID)
	}
	return false
}

// FollowFeed asks again and again until ctx ends.
func (b *Broker) FollowFeed(ctx context.Context, tracked TurnTracker) {
	var failingSince, toldAt time.Time
	retry := feedFirstRetry
	for ctx.Err() == nil {
		asked := time.Now()
		moved, err := b.feedTurn(ctx, tracked)
		if ctx.Err() != nil || errors.Is(err, errFeedStopped) {
			return
		}
		var pause time.Duration
		if err != nil {
			zap.L().Warn("the account service's feed could not be followed", zap.Error(err))
			now := b.Now()
			if failingSince.IsZero() {
				failingSince = now
			}
			if now.Sub(failingSince) >= feedFailsAlertAfter && (toldAt.IsZero() || now.Sub(toldAt) >= feedFailsAlertEvery) {
				toldAt = now
				b.alertNow(alert.KindAccountUnreachable, "the account service's feed has failed for five minutes",
					map[string]any{"failing_since": failingSince.Unix(), "error": err.Error()})
			}
			pause, retry = retry, min(2*retry, feedRetryMax)
		} else {
			failingSince, toldAt, retry = time.Time{}, time.Time{}, feedFirstRetry
			if !moved && time.Since(asked) < feedPauseOnEmpty {
				pause = feedPauseOnEmpty
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}
