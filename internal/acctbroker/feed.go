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
	feedEmptyFastAfter  = time.Second
	feedFailsAlertAfter = 5 * time.Minute
	feedFailsAlertEvery = time.Hour
)

type errFeedCallPanic struct{ v any }

func (e errFeedCallPanic) Error() string { return fmt.Sprintf("the feed call panicked: %v", e.v) }

type TurnTracker interface {
	Begin() bool
	End()
}

type feedTurnEnd int

const (
	turnEvents feedTurnEnd = iota
	turnEmpty
	turnFailed
)

func (b *Broker) feedSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (b *Broker) feedCall(ctx context.Context, cursor string) (events []AccountEvent, next string, err error, done bool) {
	callCtx, cancel := context.WithTimeout(ctx, feedCallTimeout)
	defer cancel()
	type feedAnswer struct {
		events []AccountEvent
		next   string
		err    error
	}
	answer := make(chan feedAnswer, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				answer <- feedAnswer{nil, "", errFeedCallPanic{r}}
			}
		}()
		ev, nx, e := b.Accounts.Feed(callCtx, cursor)
		answer <- feedAnswer{ev, nx, e}
	}()
	select {
	case a := <-answer:
		return a.events, a.next, a.err, true
	case <-ctx.Done():
		return nil, "", ctx.Err(), false
	}
}

func (b *Broker) readNamedUnderTracker(ctx context.Context, events []AccountEvent, next string, tracked TurnTracker) error {
	store := func() error {
		readCtx, cancel := context.WithTimeout(ctx, feedReadBudget)
		defer cancel()
		if err := b.applyFeedEvents(readCtx, events); err != nil {
			return err
		}
		b.feedCursor = next
		return b.Store.SetFeedCursor(readCtx, next)
	}
	if tracked == nil {
		return store()
	}
	if !tracked.Begin() {
		return errFeedTurnRefused
	}
	defer tracked.End()
	return store()
}

var errFeedTurnRefused = errors.New("acctbroker: the feed turn was not taken on")

func (b *Broker) feedTurn(ctx context.Context, tracked TurnTracker) (end feedTurnEnd) {
	end = turnFailed
	defer func() {
		if r := recover(); r != nil {
			zap.L().Error("a feed turn panicked; the loop goes on after the next wait",
				zap.Any("panic", r))
			end = turnFailed
		}
	}()
	cursor, err := b.Store.FeedCursor(ctx)
	if err != nil {
		zap.L().Warn("the feed cursor could not be read", zap.Error(err))
		return turnFailed
	}
	events, next, callErr, answered := b.feedCall(ctx, cursor)
	if !answered {
		return turnFailed
	}
	if callErr != nil {
		if errors.Is(callErr, ErrFeedGone) {
			if err := b.readAllPayers(ctx, next, tracked); err != nil {
				zap.L().Warn("could not read every payer after the feed lost the cursor", zap.Error(err))
				return turnFailed
			}
			end = turnEvents
			return turnEvents
		}
		if _, panicked := callErr.(errFeedCallPanic); panicked {
			zap.L().Error("the feed call panicked; the loop goes on after the next wait")
		} else {
			zap.L().Warn("the feed call failed", zap.Error(callErr))
		}
		return turnFailed
	}
	if len(events) == 0 {
		end = turnEmpty
		return turnEmpty
	}
	if err := b.readNamedUnderTracker(ctx, events, next, tracked); err != nil {
		if errors.Is(err, errFeedTurnRefused) {
			return turnFailed
		}
		zap.L().Warn("the feed answer could not be applied", zap.Error(err))
		return turnFailed
	}
	end = turnEvents
	return turnEvents
}

func (b *Broker) readAllPayers(ctx context.Context, next string, tracked TurnTracker) error {
	store := func() error {
		readCtx, cancel := context.WithTimeout(ctx, feedReadBudget)
		defer cancel()
		payers, err := b.Store.OpenOrderPayers(readCtx, b.Now().Unix())
		if err != nil {
			return err
		}
		seen := map[tripleKey]payer{}
		list := make([]payer, 0, len(payers))
		for _, p := range payers {
			k := tripleKey{p.account, p.principal, p.key}
			if prev, ok := seen[k]; !ok || (prev.address == "" && p.address != "") {
				seen[k] = p
			}
		}
		for _, p := range payers {
			if seen[tripleKey{p.account, p.principal, p.key}] == p {
				list = append(list, p)
			}
		}
		b.readPayers(readCtx, list, func(p payer, err error) {
			if err == nil {
				return
			}
			b.overdueMu.Lock()
			if b.overdue == nil {
				b.overdue = map[tripleKey]payer{}
			}
			b.overdue[tripleKey{p.account, p.principal, p.key}] = p
			b.overdueMu.Unlock()
		})
		b.feedCursor = next
		return b.Store.SetFeedCursor(readCtx, next)
	}
	if tracked == nil {
		return store()
	}
	if !tracked.Begin() {
		return errFeedTurnRefused
	}
	defer tracked.End()
	return store()
}

func (b *Broker) noteFeedFailure(now time.Time) {
	b.feedFailsMu.Lock()
	defer b.feedFailsMu.Unlock()
	if b.feedFailingSince.IsZero() {
		b.feedFailingSince = now
		return
	}
	if now.Sub(b.feedFailingSince) < feedFailsAlertAfter {
		return
	}
	if !b.feedUnreachableAt.IsZero() && now.Sub(b.feedUnreachableAt) < feedFailsAlertEvery {
		return
	}
	b.feedUnreachableAt = now
	b.alertNow(alert.KindAccountUnreachable, "no call to the account service has succeeded for the feed's alert window",
		map[string]any{"failing_since": b.feedFailingSince.Unix()})
}

func (b *Broker) clearFeedFailures(now time.Time) {
	b.feedFailsMu.Lock()
	b.feedFailingSince = time.Time{}
	b.feedFailsMu.Unlock()
}

func (b *Broker) FollowFeed(ctx context.Context, tracked TurnTracker) {
	wait := feedFirstRetry
	for ctx.Err() == nil {
		started := time.Now()
		switch b.feedTurn(ctx, tracked) {
		case turnEvents:
			wait = feedFirstRetry
			b.clearFeedFailures(b.Now())
		case turnEmpty:
			if time.Since(started) < feedEmptyFastAfter {
				if !b.feedSleep(ctx, feedPauseOnEmpty) {
					return
				}
			}
			wait = feedFirstRetry
			b.clearFeedFailures(b.Now())
		case turnFailed:
			b.noteFeedFailure(b.Now())
			if !b.feedSleep(ctx, wait) {
				return
			}
			wait *= 2
			if wait > feedRetryMax {
				wait = feedRetryMax
			}
		}
	}
}
