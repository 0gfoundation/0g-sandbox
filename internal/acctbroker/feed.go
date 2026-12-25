package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// feedTurn says whether the answer had news.
func (b *Broker) feedTurn(ctx context.Context, tracked TurnTracker) (news bool, err error) {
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
	news = lost || len(answer.events) > 0
	if news {
		if err := b.readNamedPayers(ctx, answer.events, lost); err != nil {
			return false, err
		}
	}
	// Who could not be read is asked by the next pass: the place waits for nobody.
	if answer.next == "" || answer.next == place {
		return news, nil
	}
	return news, b.Store.SetFeedCursor(ctx, answer.next)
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

func (b *Broker) readNamedPayers(ctx context.Context, events []AccountEvent, everybody bool) error {
	ctx, cancel := context.WithTimeout(ctx, feedReadBudget)
	defer cancel()
	payers, err := b.Store.OpenOrderPayers(ctx, b.Now().Unix())
	if err != nil {
		return err
	}
	named := slices.DeleteFunc(onePerTriple(payers), func(p payer) bool {
		return !everybody && !slices.ContainsFunc(events, func(ev AccountEvent) bool { return eventNamesPayer(ev, p) })
	})
	b.readPayers(ctx, named, func(p payer, err error) {
		if err == nil {
			return
		}
		b.overdueMu.Lock()
		defer b.overdueMu.Unlock()
		if b.overdue == nil {
			b.overdue = map[tripleKey]payer{}
		}
		b.overdue[tripleKey{p.account, p.principal, p.key}] = p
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
		news, err := b.feedTurn(ctx, tracked)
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
			if !news && time.Since(asked) < feedPauseOnEmpty {
				pause = feedPauseOnEmpty
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}
