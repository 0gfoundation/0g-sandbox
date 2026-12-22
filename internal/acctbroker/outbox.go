package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
)

func verdictAccountID(v Verdict) (string, bool) {
	for i := range v.Scopes {
		if v.Scopes[i].Kind == "account" {
			return v.Scopes[i].ID, true
		}
	}
	return "", false
}

func (b *Broker) refreshTriple(ctx context.Context, accountID, principalID, keyID string) error {
	unusable, err := b.Store.KeyUnusable(ctx, keyID)
	if err != nil {
		return err
	}
	if unusable {
		if err := b.refreshKeyUsability(ctx, keyID); err != nil {
			return err
		}
	}
	v, err := b.Accounts.Verdict(ctx, accountID, principalID, keyID)
	if err != nil {
		return err
	}
	return b.Store.SetTripleVerdict(ctx, TripleVerdict{
		AccountID: accountID, PrincipalID: principalID, KeyID: keyID,
		Serve: v.Serve, Reason: v.Reason, RefreshedAt: b.Now().Unix(),
	})
}

var errKeyMarkUnwritten = errors.New("acctbroker: the key mark could not be stored")

func (b *Broker) readKeyUsability(ctx context.Context, address string) (Key, error) {
	readAt := b.Now().Unix()
	key, err := b.Accounts.LookupKey(ctx, address)
	if err != nil {
		return key, err
	}
	usable := keyUsableNow(key, b.Now().Unix())
	if usable {
		marked, err := b.Store.KeyUnusable(ctx, key.KeyID)
		if err != nil {
			return key, fmt.Errorf("%w: %v", errKeyMarkUnwritten, err)
		}
		if !marked {
			return key, nil
		}
	}
	if err := b.Store.SetKeyUsable(ctx, key.KeyID, usable, readAt); err != nil {
		return key, fmt.Errorf("%w: %v", errKeyMarkUnwritten, err)
	}
	return key, nil
}

func (b *Broker) refreshKeyUsability(ctx context.Context, keyID string) error {
	readAt := b.Now().Unix()
	_, err := b.readKeyUsability(ctx, keyID)
	if errors.Is(err, ErrKeyUnknown) {
		return b.Store.SetKeyUsable(ctx, keyID, false, readAt)
	}
	return err
}

func (b *Broker) namedTriples(ctx context.Context, ev AccountEvent) ([]TripleVerdict, error) {
	orderTriples, err := b.Store.OrderTriples(ctx, ev.AccountID)
	if err != nil {
		return nil, err
	}
	seen := map[TripleVerdict]bool{}
	out := []TripleVerdict{}
	for _, tv := range orderTriples {
		if eventNamesTriple(ev, tv) {
			if !seen[tv] {
				seen[tv] = true
				out = append(out, tv)
			}
		}
	}
	return out, nil
}

func (b *Broker) applyFeedEvent(ctx context.Context, ev AccountEvent) error {
	switch ev.Type {
	case "verdict":
		if ev.AccountID == "" {
			return nil
		}
		if ev.KeyID != "" {
			return b.refreshTriple(ctx, ev.AccountID, ev.PrincipalID, ev.KeyID)
		}
		triples, err := b.namedTriples(ctx, ev)
		if err != nil {
			return err
		}
		for _, tv := range triples {
			if err := b.refreshTriple(ctx, tv.AccountID, tv.PrincipalID, tv.KeyID); err != nil {
				return err
			}
		}
		return nil
	case "suspension", "account":
		triples, err := b.namedTriples(ctx, ev)
		if err != nil {
			return err
		}
		for _, tv := range triples {
			if err := b.refreshTriple(ctx, tv.AccountID, tv.PrincipalID, tv.KeyID); err != nil {
				return err
			}
		}
		return nil
	case "principal":
		if ev.PrincipalID == "" {
			return nil
		}
		triples, err := b.Store.OrderTriplesForPrincipal(ctx, ev.PrincipalID)
		if err != nil {
			return err
		}
		for _, tv := range triples {
			if err := b.refreshTriple(ctx, tv.AccountID, tv.PrincipalID, tv.KeyID); err != nil {
				return err
			}
		}
		return nil
	case "key":
		if ev.KeyID == "" {
			return nil
		}
		return b.refreshKeyUsability(ctx, ev.KeyID)
	}
	return nil
}

func keyUsableNow(k Key, now int64) bool {
	hasSandbox := false
	for _, p := range k.Products {
		if p == "sandbox" {
			hasSandbox = true
		}
	}
	return hasSandbox && !k.Suspended && (k.ExpiresAt == 0 || k.ExpiresAt > now)
}

const feedStuckAfter = 10 * time.Minute

func feedEventID(cursor string, index int) string {
	return cursor + "#" + strconv.Itoa(index)
}

func (b *Broker) noteFeedStuck(eventID string, t time.Time) time.Time {
	b.feedStuckMu.Lock()
	defer b.feedStuckMu.Unlock()
	if b.feedStuckSince == nil {
		b.feedStuckSince = map[string]time.Time{}
	}
	first, ok := b.feedStuckSince[eventID]
	if !ok {
		b.feedStuckSince[eventID] = t
		return t
	}
	return first
}

func (b *Broker) alertStuckOnce(eventID string, ev AccountEvent, applyErr error) bool {
	b.feedStuckMu.Lock()
	if b.feedStuckAlerted == nil {
		b.feedStuckAlerted = map[string]bool{}
	}
	already := b.feedStuckAlerted[eventID]
	if !already {
		b.feedStuckAlerted[eventID] = true
	}
	b.feedStuckMu.Unlock()
	if !already {
		b.alertNow(alert.KindFeedEventStuck, "a feed event has been stuck for ten minutes; skipped",
			map[string]any{"event": eventID, "type": ev.Type, "account": ev.AccountID, "key": ev.KeyID, "error": applyErr.Error()})
	}
	return already
}

func (b *Broker) feedEventHandled(eventID string) bool {
	b.feedStuckMu.Lock()
	defer b.feedStuckMu.Unlock()
	if b.feedApplied == nil {
		return false
	}
	return b.feedApplied[eventID]
}

func (b *Broker) markFeedHandled(eventID string) {
	b.feedStuckMu.Lock()
	defer b.feedStuckMu.Unlock()
	if b.feedApplied == nil {
		b.feedApplied = map[string]bool{}
	}
	b.feedApplied[eventID] = true
}

func (b *Broker) clearFeedStuck(prefix string, n int) {
	b.feedStuckMu.Lock()
	defer b.feedStuckMu.Unlock()
	for i := 0; i < n; i++ {
		id := feedEventID(prefix, i)
		delete(b.feedStuckSince, id)
		delete(b.feedStuckAlerted, id)
		delete(b.feedApplied, id)
	}
}

func (b *Broker) PollFeed(ctx context.Context) error {
	cursor, err := b.Store.FeedCursor(ctx)
	if err != nil {
		return err
	}
	events, next, err := b.Accounts.Feed(ctx, cursor)
	if err != nil {
		return err
	}
	if len(events) == 0 {
		return nil
	}
	now := b.Now()
	for i, ev := range events {
		id := feedEventID(cursor, i)
		if b.feedEventHandled(id) {
			continue
		}
		if err := b.applyFeedEvent(ctx, ev); err != nil {
			first := b.noteFeedStuck(id, now)
			if now.Sub(first) < feedStuckAfter {
				zap.L().Warn("feed event apply failed; the cursor stays before it",
					zap.String("event", id), zap.String("type", ev.Type), zap.String("account", ev.AccountID),
					zap.String("key", ev.KeyID), zap.Error(err))
				return nil
			}
			b.alertStuckOnce(id, ev, err)
			b.markFeedHandled(id)
			continue
		}
		b.markFeedHandled(id)
	}
	b.clearFeedStuck(cursor, len(events))
	b.feedCursor = next
	return b.Store.SetFeedCursor(ctx, next)
}

func (b *Broker) refreshTriplesFromVerdicts(ctx context.Context, verdicts []Verdict, triples []TripleVerdict) {
	now := b.Now().Unix()
	for _, v := range verdicts {
		if v.PrincipalID == "" || v.KeyID == "" {
			continue
		}
		id, ok := verdictAccountID(v)
		if !ok {
			continue
		}
		for _, tv := range triples {
			if tv.AccountID != id || tv.PrincipalID != v.PrincipalID || tv.KeyID != v.KeyID {
				continue
			}
			tv.Serve = v.Serve
			tv.Reason = v.Reason
			tv.RefreshedAt = now
			if err := b.Store.SetTripleVerdict(ctx, tv); err != nil {
				zap.L().Warn("could not cache the verdict a report returned", zap.Error(err))
			}
		}
	}
}

func (b *Broker) DrainOutbox(ctx context.Context, limit int) error {
	if limit <= 0 {
		limit = 100
	}
	accounts, err := b.Store.PendingOutboxAccounts(ctx)
	if err != nil {
		return err
	}
	accounts = orderAccountsByLastReport(b, accounts)
	var firstErr error
	var tally chargeTally
	cursors := map[string]int64{}
	for len(accounts) > 0 {
		var again []string
		for _, account := range accounts {
			more, err := b.drainAccountOutbox(ctx, account, limit, &tally, cursors)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if more {
				again = append(again, account)
			}
		}
		accounts = again
	}
	if tally.windows > 0 {
		zap.L().Info("usage charged", zap.Int("accounts", len(tally.accounts)), zap.Int("windows", tally.windows),
			zap.Int64("micros", tally.micros), zap.Int64("oldest_window", tally.oldest), zap.Int64("newest_window", tally.newest))
	}
	b.alertChargesWaiting(ctx)
	return firstErr
}

type reportFailedKey struct {
	b       *Broker
	account string
}

var reportFailedMu sync.Mutex
var reportFailed = map[reportFailedKey]bool{}

func markReportOutcome(b *Broker, account string, failed bool) {
	reportFailedMu.Lock()
	reportFailed[reportFailedKey{b, account}] = failed
	reportFailedMu.Unlock()
}

func orderAccountsByLastReport(b *Broker, accounts []string) []string {
	reportFailedMu.Lock()
	defer reportFailedMu.Unlock()
	out := make([]string, 0, len(accounts))
	failed := []string{}
	for _, account := range accounts {
		if reportFailed[reportFailedKey{b, account}] {
			failed = append(failed, account)
		} else {
			out = append(out, account)
		}
	}
	return append(out, failed...)
}

const KindAccountChargesWaiting alert.Kind = "account_charges_waiting"

var chargesWaitingAlertEvery = time.Hour

var chargesWaitingMu sync.Mutex
var chargesWaitingLast = map[*Broker]time.Time{}

func (b *Broker) alertChargesWaiting(ctx context.Context) {
	if b.MaxItemAge <= 0 {
		return
	}
	waiting, err := b.Store.PendingOutboxWaiting(ctx)
	if err != nil {
		zap.L().Warn("could not read the waiting charges", zap.Error(err))
		return
	}
	if waiting.Minutes == 0 || waiting.Oldest > b.Now().Unix()-b.MaxItemAge/2 {
		return
	}
	details := map[string]any{"accounts": waiting.Accounts, "minutes": waiting.Minutes, "oldest_minute": waiting.Oldest}
	now := b.Now()
	chargesWaitingMu.Lock()
	due := now.Sub(chargesWaitingLast[b]) >= chargesWaitingAlertEvery
	if due {
		chargesWaitingLast[b] = now
	}
	chargesWaitingMu.Unlock()
	if !due {
		return
	}
	zap.L().Error("usage minutes wait for the account service past half their lifetime",
		zap.Int64("accounts", waiting.Accounts), zap.Int64("minutes", waiting.Minutes),
		zap.Int64("oldest_minute", waiting.Oldest))
	b.alertNow(KindAccountChargesWaiting,
		"usage minutes are older than half of the item age and still waiting for the account service", details)
}

type chargeTally struct {
	accounts               map[string]bool
	windows                int
	micros, oldest, newest int64
}

func (t *chargeTally) add(entries []chargedWindow) {
	if t.accounts == nil {
		t.accounts = map[string]bool{}
	}
	for i := range entries {
		entry := entries[i].entry
		t.accounts[entry.AccountID] = true
		if t.windows == 0 || entry.WindowStart < t.oldest {
			t.oldest = entry.WindowStart
		}
		t.newest = max(t.newest, entry.WindowStart)
		t.windows++
		for j := range entry.Items {
			if entries[i].refused[entry.Items[j].EventID] {
				continue
			}
			t.micros += entry.Items[j].AmountMicros
		}
	}
}

// How much of one account a pass sends before the other accounts get their turn.
const drainItemsPerAccount = 1000

const reportItemsPerCallDefault = 200

var drainWriteTimeout = 5 * time.Second

var reportCallTimeout = 15 * time.Second

func (b *Broker) drainAccountOutbox(ctx context.Context, account string, limit int, tally *chargeTally, cursors map[string]int64) (more bool, err error) {
	perCall := b.ReportItemsPerCall
	if perCall <= 0 {
		perCall = reportItemsPerCallDefault
	}
	itemsSent := 0
	afterSeq := cursors[account]
	for {
		pending, err := b.Store.PendingOutboxForAccount(ctx, account, limit, afterSeq)
		if err != nil {
			return false, err
		}
		if len(pending) == 0 {
			return false, nil
		}
		var batch []OutboxEntry
		var emptied []int64
		batchItems := 0
		turnOver := false
		for i := range pending {
			entry := pending[i]
			if len(entry.Items) == 0 {
				emptied = append(emptied, entry.Seq)
				afterSeq = entry.Seq
				continue
			}
			if len(batch) > 0 && batchItems+len(entry.Items) > perCall {
				break
			}
			if itemsSent+batchItems > 0 && itemsSent+batchItems+len(entry.Items) > drainItemsPerAccount {
				turnOver = true
				break
			}
			batch = append(batch, entry)
			batchItems += len(entry.Items)
			afterSeq = entry.Seq
		}
		if len(batch) == 0 && len(emptied) == 0 {
			return false, nil
		}
		var sent []SentOutbox
		var poisoned []int64
		var charged []chargedWindow
		if len(batch) > 0 {
			itemsSent += batchItems
			var sentNow []SentOutbox
			var poisonedNow []int64
			var chargedNow []chargedWindow
			sentNow, poisonedNow, chargedNow, err = b.reportWindows(ctx, account, batch)
			if err != nil {
				markReportOutcome(b, account, true)
				zap.L().Warn("account report failed; windows kept for retry",
					zap.String("account", account), zap.Int("windows", len(batch)), zap.Error(err))
				return false, err
			}
			markReportOutcome(b, account, false)
			sent = append(sent, sentNow...)
			poisoned = append(poisoned, poisonedNow...)
			charged = chargedNow
		}
		for _, seq := range emptied {
			sent = append(sent, SentOutbox{Seq: seq})
		}
		cursors[account] = afterSeq
		if len(sent) > 0 || len(poisoned) > 0 {
			writeCtx, cancel := context.WithTimeout(context.Background(), drainWriteTimeout)
			werr := b.Store.MarkOutboxOutcomes(writeCtx, sent, poisoned)
			cancel()
			if werr != nil {
				return false, werr
			}
			tally.add(charged)
		}
		if ctx.Err() != nil {
			return false, nil
		}
		if turnOver {
			return true, nil
		}
	}
}

type chargedWindow struct {
	entry   OutboxEntry
	refused map[string]bool
}

func (b *Broker) reportWindows(ctx context.Context, account string, batch []OutboxEntry) (sent []SentOutbox, poisoned []int64, charged []chargedWindow, err error) {
	items := make([]UsageItemReport, 0, 64)
	for i := range batch {
		for j := range batch[i].Items {
			it := batch[i].Items[j]
			items = append(items, UsageItemReport{
				EventID:        it.EventID,
				WindowStart:    it.WindowStart,
				WindowEnd:      it.WindowEnd,
				AccountID:      it.AccountID,
				PrincipalID:    it.PrincipalID,
				KeyID:          it.KeyID,
				SKU:            it.SKU,
				Unit:           it.Unit,
				QuantityMicros: it.QuantityMicros,
				RateMicros:     it.RateMicros,
				AmountMicros:   it.AmountMicros,
				ProviderMicros: it.ProviderMicros,
				ProviderID:     it.ProviderID,
				Resource:       it.Resource,
			})
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, reportCallTimeout)
	outcomes, verdicts, rerr := b.Accounts.ReportUsage(callCtx, items)
	cancel()
	if rerr != nil {
		return nil, nil, nil, rerr
	}
	triples := []TripleVerdict{}
	seenTriple := map[TripleVerdict]bool{}
	for i := range batch {
		for j := range batch[i].Items {
			it := batch[i].Items[j]
			tv := TripleVerdict{AccountID: it.AccountID, PrincipalID: it.PrincipalID, KeyID: it.KeyID}
			if !seenTriple[tv] {
				seenTriple[tv] = true
				triples = append(triples, tv)
			}
		}
	}
	b.refreshTriplesFromVerdicts(ctx, verdicts, triples)
	byEventID := map[string]ItemOutcome{}
	for _, oc := range outcomes {
		byEventID[oc.EventID] = oc
	}
	for i := range batch {
		entry := batch[i]
		answered := true
		chargeable := false
		refusedIDs := []string{}
		refused := map[string]bool{}
		for j := range entry.Items {
			it := entry.Items[j]
			oc, ok := byEventID[it.EventID]
			if !ok {
				zap.L().Warn("account answered without an outcome for an item",
					zap.String("event_id", it.EventID),
					zap.String("provider", entry.ProviderAppID),
					zap.String("sandbox", entry.SandboxID),
					zap.Int64("window_start", entry.WindowStart))
				answered = false
				break
			}
			switch oc.Outcome {
			case "applied", "duplicate":
				chargeable = true
			case "held":
				chargeable = true
				b.alertHeldOnce(entry.AccountID)
				zap.L().Warn("account held a usage item",
					zap.String("event_id", oc.EventID), zap.String("reason", oc.Reason))
			case "rejected", "event_id_collision":
				kind := alert.KindAccountItemRejected
				if oc.Outcome == "event_id_collision" {
					kind = alert.KindAccountItemCollision
				}
				b.alertNow(kind, "account refused a usage item; kept and never re-sent unchanged",
					map[string]any{"event_id": oc.EventID, "outcome": oc.Outcome, "reason": oc.Reason})
				zap.L().Warn("account refused a usage item; kept and never re-sent unchanged",
					zap.String("event_id", oc.EventID), zap.String("outcome", oc.Outcome), zap.String("reason", oc.Reason))
				refusedIDs = append(refusedIDs, it.EventID)
				refused[it.EventID] = true
			default:
				zap.L().Warn("account returned an unknown outcome",
					zap.String("event_id", oc.EventID), zap.String("outcome", oc.Outcome))
				answered = false
			}
		}
		if !answered {
			continue
		}
		if !chargeable {
			poisoned = append(poisoned, entry.Seq)
			continue
		}
		sent = append(sent, SentOutbox{Seq: entry.Seq, RefusedIDs: refusedIDs})
		charged = append(charged, chargedWindow{entry: entry, refused: refused})
	}
	return sent, poisoned, charged, nil
}

const heldAlertEveryAccount = time.Hour

func (b *Broker) alertHeldOnce(account string) {
	now := b.Now().Unix()
	b.heldAlertsMu.Lock()
	if b.heldAlerts == nil {
		b.heldAlerts = map[string]int64{}
	}
	last, seen := b.heldAlerts[account]
	due := !seen || now-last >= int64(heldAlertEveryAccount/time.Second)
	if due {
		b.heldAlerts[account] = now
	}
	b.heldAlertsMu.Unlock()
	if due {
		b.alertNow(alert.KindAccountItemHeld, "the account service held a usage item",
			map[string]any{"account": account, "last_alert": last})
	}
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

const usageKeepDaysDefault = 30

func (b *Broker) CleanOldRows(ctx context.Context) error {
	days := b.UsageKeepDays
	if days <= 0 {
		days = usageKeepDaysDefault
	}
	_, err := b.Store.CleanOldRows(ctx, days, b.Now().Unix())
	return err
}

func (b *Broker) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return b.Accounts.ReclaimCheck(ctx, accountID)
}
