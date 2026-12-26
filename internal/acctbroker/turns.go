package acctbroker

import (
	"context"
	"math"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	reportCallsAtOnceDefault  = 4
	reportItemsPerCallDefault = 200
	// A minute this close to its last hour may be too old when the account service looks at it.
	reportAgeMargin = 30 * time.Second
	// How many passes the broker remembers the calls of an account that has no charges waiting.
	reportTurnKeptPasses = 60
)

var reportCallTimeout = 15 * time.Second

var drainWriteTimeout = 5 * time.Second

// What the broker remembers of an account's calls. It is lost with the process and costs nobody a charge.
type reportTurn struct {
	lastCall int64 // the latest call that came to an end, counted over all accounts
	failing  bool  // the next pass takes it for one that does not answer
	failures int   // calls in a row that failed
	maxItems int   // of the next call; 0 is the full size
	lastPass int64 // the latest pass that found charges waiting
}

type standing int

const (
	answering  standing = iota // the one with the oldest charge goes first
	failing                    // the one whose latest call is the longest ago goes first
	onlyTooOld                 // what waits will be refused for its age, so everything else goes first
)

// An account in the line of a pass.
type waitingAccount struct {
	id       string
	standing standing
	oldest   int64
	lastCall int64
	after    OutboxPlace
	tooOld   bool // has minutes the account service refuses for their age
	inPart   bool // a call of this pass left something without an outcome
}

func (a waitingAccount) before(b waitingAccount) bool {
	if a.standing == answering && a.oldest != b.oldest {
		return a.oldest < b.oldest
	}
	return a.lastCall < b.lastCall
}

type outboxQueue struct {
	mu           sync.Mutex
	waiting      []waitingAccount
	failingCalls int
	tally        chargeTally
	firstErr     error
	panicked     any
}

// next picks whose turn it is. One of the calls at the same time is kept for accounts whose latest call brought no full answer: whoever
// does not answer never holds up the others with more than that one, and whoever answers again is found although the others fill the pass.
func (q *outboxQueue) next() (waitingAccount, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	order := []standing{answering, failing, onlyTooOld}
	if q.failingCalls == 0 {
		order = []standing{failing, answering, onlyTooOld}
	}
	for _, wanted := range order {
		first := -1
		for i := range q.waiting {
			if q.waiting[i].standing == wanted && (first < 0 || q.waiting[i].before(q.waiting[first])) {
				first = i
			}
		}
		if first < 0 {
			continue
		}
		account := q.waiting[first]
		q.waiting = append(q.waiting[:first], q.waiting[first+1:]...)
		if wanted == failing {
			q.failingCalls++
		}
		return account, true
	}
	return waitingAccount{}, false
}

func (q *outboxQueue) finish(was standing, account waitingAccount, end turnEnd) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if was == failing {
		q.failingCalls--
	}
	q.tally.add(end.charged)
	if q.firstErr == nil {
		q.firstErr = end.err
	}
	if q.panicked == nil {
		q.panicked = end.panicked
	}
	if end.more {
		q.waiting = append(q.waiting, account)
	}
}

// DrainOutbox reports the charges that wait, several accounts at the same time and one call for each at a time.
func (b *Broker) DrainOutbox(ctx context.Context, limit int) error {
	defer b.alertChargesWaiting(ctx)
	if !b.resending.TryRLock() {
		return nil // the next pass takes what is being made to wait
	}
	defer b.resending.RUnlock()
	if limit <= 0 {
		limit = 100
	}
	backlogs, err := b.Store.PendingOutboxAccounts(ctx, b.oldestTaken(), b.Now().Unix())
	if err != nil {
		return err
	}
	atOnce := b.ReportCallsAtOnce
	if atOnce <= 0 {
		atOnce = reportCallsAtOnceDefault
	}
	atOnce = max(atOnce, 2) // one of them is kept for accounts whose latest call failed
	q := &outboxQueue{waiting: b.lineUp(backlogs)}
	var wg sync.WaitGroup
	for range min(atOnce, len(backlogs)) {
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

// oldestTaken is the start of the oldest minute the account service still takes.
func (b *Broker) oldestTaken() int64 {
	if b.MaxItemAge <= 0 {
		return 0
	}
	return b.Now().Add(reportAgeMargin-time.Minute).Unix() - b.MaxItemAge
}

func (b *Broker) lineUp(backlogs []AccountBacklog) []waitingAccount {
	b.reportTurnsMu.Lock()
	defer b.reportTurnsMu.Unlock()
	if b.reportTurns == nil {
		b.reportTurns = map[string]reportTurn{}
	}
	b.reportPasses++
	line := make([]waitingAccount, 0, len(backlogs))
	for _, backlog := range backlogs {
		turn := b.reportTurns[backlog.AccountID]
		turn.lastPass = b.reportPasses
		b.reportTurns[backlog.AccountID] = turn
		account := waitingAccount{id: backlog.AccountID, oldest: backlog.Oldest, lastCall: turn.lastCall, tooOld: backlog.TooOld}
		if backlog.Oldest == 0 {
			account.standing = onlyTooOld
		} else if turn.failing {
			account.standing = failing
		}
		line = append(line, account)
	}
	for account, turn := range b.reportTurns {
		if b.reportPasses-turn.lastPass > reportTurnKeptPasses {
			delete(b.reportTurns, account)
		}
	}
	return line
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

// noteCall counts a call that came to an end. After one that failed the next has half its items. Answers let the calls grow again: to
// what fits into half of the time limit at the pace of the latest, and in any case by a quarter, or by a single minute when the latest
// took so long that a quarter more could go past the limit.
func (b *Broker) noteCall(account *waitingAccount, items int, took time.Duration, end callEnd) {
	if end == callCut { // the account keeps its place
		return
	}
	failed := end == callFailed || end == callHung
	b.reportTurnsMu.Lock()
	defer b.reportTurnsMu.Unlock()
	b.reportCalls++
	turn := b.reportTurns[account.id]
	turn.lastCall, account.lastCall = b.reportCalls, b.reportCalls
	account.inPart = account.inPart || end == callAnsweredInPart
	turn.failures++
	if !failed {
		turn.failures = 0
	}
	if account.standing != onlyTooOld {
		if !failed {
			account.standing = answering
		} else if end == callHung || turn.failures > 1 { // a first error may be due to the size: the smaller call keeps the place
			account.standing = failing
		}
		turn.failing = account.standing == failing || account.inPart
	}
	switch {
	case failed:
		turn.maxItems = max(items/2, 1)
	case turn.maxItems > 0:
		more := 3 // a running minute
		if took < reportCallTimeout*3/4 {
			more = max(more, items/4)
		}
		turn.maxItems = max(turn.maxItems, items+more, int(int64(items)*int64(reportCallTimeout/2)/max(int64(took), 1)))
		if turn.maxItems >= b.itemsPerCall() {
			turn.maxItems = 0
		}
	}
	b.reportTurns[account.id] = turn
}

type turnEnd struct {
	charged  []chargedWindow
	more     bool // the account has a next place in the line
	err      error
	panicked any
}

func (b *Broker) takeTurn(ctx context.Context, q *outboxQueue, account waitingAccount, limit int) {
	was := account.standing
	var end turnEnd
	defer func() {
		if r := recover(); r != nil {
			zap.L().Error("the report of an account's charges panicked", zap.String("account", account.id), zap.Any("panic", r))
			b.noteCall(&account, 0, 0, callHung)
			end = turnEnd{panicked: r}
		}
		q.finish(was, account, end)
	}()
	end = b.reportNext(ctx, &account, limit)
}

// reportNext makes one call with the account's oldest windows, stores what became of them and finds the account's next place. An
// account whose call failed is tried again in the same pass with half the items, down to a call with one window. One that hangs costs
// a quarter of the pass, so it waits for the next.
func (b *Broker) reportNext(ctx context.Context, account *waitingAccount, limit int) turnEnd {
	maxItems := b.itemsOfNextCall(account.id)
	maxWindows := min(limit, maxItems)
	after, before := account.after, int64(math.MaxInt64)
	if taken := b.oldestTaken(); account.standing == onlyTooOld {
		before = taken
	} else if after.WindowStart < taken {
		after = OutboxPlace{WindowStart: taken - 1, Seq: math.MaxInt64}
	}
	pending, err := b.Store.PendingOutboxForAccount(ctx, account.id, after, before, b.Now().Unix(), maxWindows+1)
	if err != nil {
		return turnEnd{err: err}
	}
	var batch []OutboxEntry
	var empty []int64
	items, n := 0, 0
	for ; n < len(pending) && n < maxWindows; n++ {
		entry := pending[n]
		if len(batch) > 0 && items+len(entry.Items) > maxItems {
			break
		}
		if len(entry.Items) == 0 {
			empty = append(empty, entry.Seq)
			continue
		}
		batch = append(batch, entry)
		items += len(entry.Items)
	}
	var call reportCall
	if len(batch) > 0 {
		call, err = b.reportWindows(ctx, batch)
		b.noteCall(account, items, call.took, call.end)
		if err != nil {
			zap.L().Warn("account report failed; windows kept for retry",
				zap.String("account", account.id), zap.Int("windows", len(batch)), zap.Error(err))
			return turnEnd{err: err, more: call.end == callFailed && len(batch) > 1}
		}
	}
	for _, seq := range empty {
		call.results = append(call.results, OutboxResult{Seq: seq, Sent: true})
	}
	if len(call.results) > 0 {
		writeCtx, cancel := context.WithTimeout(context.Background(), drainWriteTimeout)
		defer cancel()
		if err := b.Store.MarkOutboxOutcomes(writeCtx, call.results, call.verdicts, b.Now().Unix()); err != nil {
			return turnEnd{err: err}
		}
	}
	end := turnEnd{charged: call.charged}
	if n < len(pending) {
		account.after = OutboxPlace{WindowStart: pending[n-1].WindowStart, Seq: pending[n-1].Seq}
		account.oldest, end.more = pending[n].WindowStart, true
	} else if account.tooOld && account.standing != onlyTooOld {
		account.after, account.standing, end.more = OutboxPlace{}, onlyTooOld, true
	}
	return end
}
