package acctbroker

import (
	"context"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	reportCallsAtOnceDefault  = 8
	reportItemsPerCallDefault = 200
	// How many passes the broker remembers the turns of an account that has no charges waiting.
	reportTurnKeptPasses = 60
)

var reportCallTimeout = 15 * time.Second

var drainWriteTimeout = 5 * time.Second

type reportTurn struct {
	lastCall int64 // its latest call that came to an end, counted over all accounts
	maxItems int   // of its next call; 0 is the full size
	lastPass int64 // the latest pass that found charges of it waiting
}

type waitingAccount struct {
	id       string
	afterSeq int64
}

type outboxQueue struct {
	mu       sync.Mutex
	waiting  []waitingAccount
	tally    chargeTally
	firstErr error
	panicked any
}

func (q *outboxQueue) next() (waitingAccount, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiting) == 0 {
		return waitingAccount{}, false
	}
	account := q.waiting[0]
	q.waiting = q.waiting[1:]
	return account, true
}

func (q *outboxQueue) finish(account waitingAccount, charged []chargedWindow, more bool, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tally.add(charged)
	if q.firstErr == nil {
		q.firstErr = err
	}
	if more {
		q.waiting = append(q.waiting, account)
	}
}

func (q *outboxQueue) notePanic(r any) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.panicked == nil {
		q.panicked = r
	}
}

// DrainOutbox reports the charges that wait. A turn is one call for one account; several accounts have their turn at the same time,
// and the account whose last call is the longest ago comes first. So one that hangs, fails or has a big backlog gets its turn and
// never the turn of another.
func (b *Broker) DrainOutbox(ctx context.Context, limit int) error {
	defer b.alertChargesWaiting(ctx)
	if limit <= 0 {
		limit = 100
	}
	accounts, err := b.Store.PendingOutboxAccounts(ctx)
	if err != nil {
		return err
	}
	q := &outboxQueue{waiting: b.longestWaitFirst(accounts)}
	atOnce := b.ReportCallsAtOnce
	if atOnce <= 0 {
		atOnce = reportCallsAtOnceDefault
	}
	var wg sync.WaitGroup
	for range min(atOnce, len(accounts)) {
		wg.Go(func() {
			for ctx.Err() == nil {
				account, ok := q.next()
				if !ok {
					return
				}
				b.takeTurn(ctx, q, account, limit)
			}
		})
	}
	wg.Wait()
	if t := q.tally; t.windows > 0 {
		zap.L().Info("usage charged", zap.Int("accounts", len(t.accounts)), zap.Int("windows", t.windows),
			zap.Int64("micros", t.micros), zap.Int64("oldest_window", t.oldest), zap.Int64("newest_window", t.newest))
	}
	if q.panicked != nil {
		panic(q.panicked)
	}
	if q.firstErr == nil && len(q.waiting) > 0 {
		return ctx.Err()
	}
	return q.firstErr
}

func (b *Broker) longestWaitFirst(accounts []string) []waitingAccount {
	b.reportTurnsMu.Lock()
	defer b.reportTurnsMu.Unlock()
	if b.reportTurns == nil {
		b.reportTurns = map[string]reportTurn{}
	}
	b.reportPasses++
	order := make([]waitingAccount, len(accounts))
	for i, account := range accounts {
		order[i].id = account
		turn := b.reportTurns[account]
		turn.lastPass = b.reportPasses
		b.reportTurns[account] = turn
	}
	for account, turn := range b.reportTurns {
		if b.reportPasses-turn.lastPass > reportTurnKeptPasses {
			delete(b.reportTurns, account)
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		return b.reportTurns[order[i].id].lastCall < b.reportTurns[order[j].id].lastCall
	})
	return order
}

func (b *Broker) itemsPerCall() int {
	if b.ReportItemsPerCall > 0 {
		return b.ReportItemsPerCall
	}
	return reportItemsPerCallDefault
}

func (b *Broker) itemsOfNextCall(account string) int {
	b.reportTurnsMu.Lock()
	defer b.reportTurnsMu.Unlock()
	if n := b.reportTurns[account].maxItems; n > 0 {
		return n
	}
	return b.itemsPerCall()
}

type callEnd int

const (
	callAnswered callEnd = iota
	callFailed
	callTimedOut
)

// noteCall counts a call that came to an end. One that ran out of time is tried again with half its items; an answer brings the full
// size back.
func (b *Broker) noteCall(account string, items int, end callEnd) {
	b.reportTurnsMu.Lock()
	defer b.reportTurnsMu.Unlock()
	b.reportCalls++
	turn := b.reportTurns[account]
	turn.lastCall = b.reportCalls
	switch end {
	case callTimedOut:
		turn.maxItems = max(items/2, 1)
	case callAnswered:
		turn.maxItems = 0
	}
	b.reportTurns[account] = turn
}

func (b *Broker) takeTurn(ctx context.Context, q *outboxQueue, account waitingAccount, limit int) {
	defer func() {
		if r := recover(); r != nil {
			zap.L().Error("the report of an account's charges panicked", zap.String("account", account.id), zap.Any("panic", r))
			b.noteCall(account.id, 0, callFailed)
			q.notePanic(r)
		}
	}()
	charged, more, err := b.reportNext(ctx, &account, limit)
	q.finish(account, charged, more, err)
}

// reportNext makes one call with the account's next windows and stores what became of them. more says that others may wait behind them.
func (b *Broker) reportNext(ctx context.Context, account *waitingAccount, limit int) (charged []chargedWindow, more bool, err error) {
	maxItems := b.itemsOfNextCall(account.id)
	rows := min(limit, maxItems)
	pending, err := b.Store.PendingOutboxForAccount(ctx, account.id, rows, account.afterSeq)
	if err != nil {
		return nil, false, err
	}
	more = len(pending) == rows
	var batch []OutboxEntry
	var sent []SentOutbox
	items, afterSeq := 0, account.afterSeq
	for _, entry := range pending {
		if len(batch) > 0 && items+len(entry.Items) > maxItems {
			more = true
			break
		}
		if len(entry.Items) == 0 {
			sent = append(sent, SentOutbox{Seq: entry.Seq})
		} else {
			batch = append(batch, entry)
			items += len(entry.Items)
		}
		afterSeq = entry.Seq
	}
	var refused []int64
	if len(batch) > 0 {
		var answered []SentOutbox
		answered, refused, charged, err = b.reportWindows(ctx, account.id, batch)
		if err != nil {
			zap.L().Warn("account report failed; windows kept for retry",
				zap.String("account", account.id), zap.Int("windows", len(batch)), zap.Error(err))
			return nil, false, err
		}
		sent = append(sent, answered...)
	}
	account.afterSeq = afterSeq
	if len(sent) > 0 || len(refused) > 0 {
		writeCtx, cancel := context.WithTimeout(context.Background(), drainWriteTimeout)
		defer cancel()
		if err := b.Store.MarkOutboxOutcomes(writeCtx, sent, refused); err != nil {
			return nil, false, err
		}
	}
	return charged, more, nil
}
