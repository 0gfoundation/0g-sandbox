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
	if v.AccountID != "" {
		return v.AccountID, true
	}
	for i := range v.Scopes {
		if v.Scopes[i].Kind == "account" {
			return v.Scopes[i].ID, true
		}
	}
	return "", false
}

// sponsorOf is the account that pays when it is not the key's own.
func sponsorOf(accountID string, v Verdict) string {
	if v.PayerID == accountID {
		return ""
	}
	return v.PayerID
}

type payer struct {
	account, principal, key, address string
	refreshedAt                      int64
}

func (b *Broker) readTripleVerdict(ctx context.Context, accountID, principalID, keyID string, begun int64) error {
	v, err := b.Accounts.Verdict(ctx, accountID, principalID, keyID)
	if err != nil {
		return err
	}
	return b.Store.SetTripleVerdict(ctx, TripleVerdict{
		AccountID: accountID, PrincipalID: principalID, KeyID: keyID,
		Serve: v.Serve, Reason: v.Reason, PayerID: sponsorOf(accountID, v), RefreshedAt: begun, Cursor: v.Cursor,
	})
}

func (b *Broker) readPayer(ctx context.Context, p payer) error {
	begun := b.Now().Unix()
	if p.address == "" {
		return b.readTripleVerdict(ctx, p.account, p.principal, p.key, begun)
	}
	lookup, cancel := context.WithTimeout(ctx, keyLookupLimit)
	defer cancel()
	key, err := b.Accounts.LookupKey(lookup, p.address)
	if errors.Is(err, ErrKeyUnknown) {
		return b.Store.SetKeyUsable(ctx, p.key, false, begun, 0)
	}
	if err != nil {
		return err
	}
	if key.KeyID != p.key || key.AccountID != p.account || key.PrincipalID != p.principal {
		return b.Store.SetKeyUsable(ctx, p.key, false, begun, key.Cursor)
	}
	if err := b.Store.SetKeyUsable(ctx, p.key, keyUsableNow(key, b.Now().Unix()), begun, key.Cursor); err != nil {
		return fmt.Errorf("%w: %v", errKeyMarkUnwritten, err)
	}
	if key.Verdict == nil {
		return b.readTripleVerdict(ctx, p.account, p.principal, p.key, begun)
	}
	v := *key.Verdict
	return b.Store.SetTripleVerdict(ctx, TripleVerdict{
		AccountID: p.account, PrincipalID: p.principal, KeyID: p.key,
		Serve: v.Serve, Reason: v.Reason, PayerID: sponsorOf(p.account, v), RefreshedAt: begun, Cursor: key.Cursor,
	})
}

// verdictOf asks while somebody waits for the answer. A lookup that brought a
// verdict is that answer; nobody is asked again.
func (b *Broker) verdictOf(ctx context.Context, key Key) (Verdict, error) {
	if key.Verdict != nil {
		return *key.Verdict, nil
	}
	ctx, cancel := context.WithTimeout(ctx, verdictLimit)
	defer cancel()
	return b.Accounts.Verdict(ctx, key.AccountID, key.PrincipalID, key.KeyID)
}

var errKeyMarkUnwritten = errors.New("acctbroker: the key mark could not be stored")

func (b *Broker) readKeyUsability(ctx context.Context, address string) (key Key, begun int64, err error) {
	begun = b.Now().Unix()
	lookup, cancel := context.WithTimeout(ctx, keyLookupLimit)
	defer cancel()
	key, err = b.Accounts.LookupKey(lookup, address)
	if err != nil {
		return key, begun, err
	}
	usable := keyUsableNow(key, b.Now().Unix())
	if usable {
		marked, err := b.Store.KeyUnusable(ctx, key.KeyID)
		if err != nil {
			return key, begun, fmt.Errorf("%w: %v", errKeyMarkUnwritten, err)
		}
		if !marked {
			return key, begun, nil
		}
	}
	if err := b.Store.SetKeyUsable(ctx, key.KeyID, usable, begun, key.Cursor); err != nil {
		return key, begun, fmt.Errorf("%w: %v", errKeyMarkUnwritten, err)
	}
	return key, begun, nil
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
		if ev.AccountID == "" || p.account != ev.AccountID {
			return false
		}
		if ev.PrincipalID != "" && p.principal != ev.PrincipalID {
			return false
		}
		if ev.KeyID != "" && p.key != ev.KeyID {
			return false
		}
		return true
	}
	return false
}

type payerPanic struct{ v any }

func (p payerPanic) Error() string { return fmt.Sprintf("payer read panicked: %v", p.v) }

func (b *Broker) readPayers(ctx context.Context, payers []payer, onDone func(p payer, err error)) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, refreshMaxConcurrency)
	for _, p := range payers {
		wg.Add(1)
		sem <- struct{}{}
		go func(p payer) {
			defer wg.Done()
			defer func() { <-sem }()
			var err error
			defer func() {
				if r := recover(); r != nil {
					err = payerPanic{r}
				}
				onDone(p, err)
			}()
			readCtx, cancel := context.WithTimeout(ctx, refreshReadDeadline)
			defer cancel()
			err = b.readPayer(readCtx, p)
		}(p)
	}
	wg.Wait()
}

func (b *Broker) namedOpenPayers(ctx context.Context, events []AccountEvent) ([]payer, error) {
	payers, err := b.Store.OpenOrderPayers(ctx, b.Now().Unix())
	if err != nil {
		return nil, err
	}
	out := []payer{}
	for _, p := range onePerTriple(payers) {
		for _, ev := range events {
			if eventNamesPayer(ev, p) {
				out = append(out, p)
				break
			}
		}
	}
	return out, nil
}

func (b *Broker) applyFeedEvents(ctx context.Context, events []AccountEvent) error {
	named, err := b.namedOpenPayers(ctx, events)
	if err != nil {
		return err
	}
	b.readPayers(ctx, named, func(p payer, err error) {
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
	return nil
}

func (b *Broker) applyFeedEvent(ctx context.Context, ev AccountEvent) error {
	named, err := b.namedOpenPayers(ctx, []AccountEvent{ev})
	if err != nil {
		return err
	}
	var first error
	b.readPayers(ctx, named, func(p payer, err error) {
		if err != nil && first == nil {
			first = err
		}
	})
	return first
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
		if errors.Is(err, ErrFeedGone) {
			return b.readAllPayers(ctx, next, nil)
		}
		return err
	}
	if len(events) == 0 {
		return nil
	}
	if err := b.applyFeedEvents(ctx, events); err != nil {
		return err
	}
	b.feedCursor = next
	return b.Store.SetFeedCursor(ctx, next)
}

func (b *Broker) refreshTriplesFromVerdicts(ctx context.Context, verdicts []Verdict, triples []TripleVerdict, begun int64) {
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
			tv.PayerID = sponsorOf(id, v)
			tv.RefreshedAt = begun
			tv.Cursor = v.Cursor
			if err := b.Store.SetTripleVerdict(ctx, tv); err != nil {
				zap.L().Warn("could not cache the verdict a report returned", zap.Error(err))
			}
		}
	}
}

const KindAccountChargesWaiting alert.Kind = "account_charges_waiting"

var chargesWaitingAlertEvery = time.Hour

func (b *Broker) alertChargesWaiting(ctx context.Context) {
	if b.MaxItemAge <= 0 {
		return
	}
	// The pass may be over because the account service hangs, and that is when somebody has to hear of it.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainWriteTimeout)
	defer cancel()
	waiting, err := b.Store.PendingOutboxWaiting(readCtx)
	if err != nil {
		zap.L().Warn("could not read the waiting charges", zap.Error(err))
		return
	}
	if waiting.Minutes == 0 || waiting.Oldest > b.Now().Unix()-b.MaxItemAge/2 {
		return
	}
	now := b.Now()
	b.reportTurnsMu.Lock()
	due := now.Sub(b.chargesWaitingAlerted) >= chargesWaitingAlertEvery
	if due {
		b.chargesWaitingAlerted = now
	}
	b.reportTurnsMu.Unlock()
	if !due {
		return
	}
	zap.L().Error("usage minutes wait for the account service past half their lifetime",
		zap.Int64("accounts", waiting.Accounts), zap.Int64("minutes", waiting.Minutes),
		zap.Int64("oldest_minute", waiting.Oldest))
	b.alertNow(KindAccountChargesWaiting,
		"usage minutes are older than half of the item age and still waiting for the account service",
		map[string]any{"accounts": waiting.Accounts, "minutes": waiting.Minutes, "oldest_minute": waiting.Oldest})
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

type chargedWindow struct {
	entry   OutboxEntry
	refused map[string]bool
}

type callEnd int

const (
	callAnswered callEnd = iota
	callAnsweredInPart
	callFailed
	callHung // no answer within its time limit
	callCut  // the pass came to its end first
)

type reportCall struct {
	end     callEnd
	took    time.Duration
	sent    []SentOutbox
	refused []int64
	charged []chargedWindow
}

func (b *Broker) reportWindows(ctx context.Context, batch []OutboxEntry) (call reportCall, err error) {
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
	begun := time.Now()
	outcomes, verdicts, err := b.Accounts.ReportUsage(callCtx, items)
	reportBegun := b.Now().Unix()
	call.took = time.Since(begun)
	hung := callCtx.Err() != nil
	cancel()
	if err != nil {
		switch {
		case ctx.Err() != nil:
			call.end = callCut
		case hung:
			call.end = callHung
		default:
			call.end = callFailed
		}
		return call, err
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
	b.refreshTriplesFromVerdicts(ctx, verdicts, triples, reportBegun)
	byEventID := map[string]ItemOutcome{}
	for _, oc := range outcomes {
		byEventID[oc.EventID] = oc
	}
	for i := range batch {
		entry := batch[i]
		answered := true
		chargeable := false
		waiting := false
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
				if reasonWaitsOverThere(oc.Reason) {
					b.alertItemsWaiting(entry.AccountID, it.EventID, oc.Reason)
					waiting = true
					continue
				}
				kind := alert.KindAccountItemRejected
				if oc.Outcome == "event_id_collision" {
					kind = alert.KindAccountItemCollision
				}
				b.alertNow(kind, "account refused a usage item; kept and never re-sent unchanged",
					map[string]any{"account": entry.AccountID, "event_id": oc.EventID, "outcome": oc.Outcome, "reason": oc.Reason})
				zap.L().Warn("account refused a usage item; kept and never re-sent unchanged",
					zap.String("account", entry.AccountID), zap.String("event_id", oc.EventID), zap.String("outcome", oc.Outcome), zap.String("reason", oc.Reason))
				refusedIDs = append(refusedIDs, it.EventID)
				refused[it.EventID] = true
			default:
				zap.L().Warn("account returned an unknown outcome",
					zap.String("event_id", oc.EventID), zap.String("outcome", oc.Outcome))
				answered = false
			}
		}
		if !answered || waiting {
			continue
		}
		if !chargeable {
			call.refused = append(call.refused, entry.Seq)
			continue
		}
		call.sent = append(call.sent, SentOutbox{Seq: entry.Seq, RefusedIDs: refusedIDs})
		call.charged = append(call.charged, chargedWindow{entry: entry, refused: refused})
	}
	if len(call.sent)+len(call.refused) < len(batch) {
		call.end = callAnsweredInPart
	}
	return call, nil
}

const heldAlertEveryAccount = time.Hour

// reasonWaitsOverThere: the refusal names a setting or a clock of the account
// service, not the item, so the item is sent again once that is right.
func reasonWaitsOverThere(reason string) bool {
	switch reason {
	case "unknown_sku", "over_item_max", "in_future":
		return true
	}
	return false
}

var itemsWaitingAlertEvery = time.Hour

func (b *Broker) alertItemsWaiting(account, eventID, reason string) {
	now := b.Now()
	b.waitingAlertsMu.Lock()
	if b.waitingAlerts == nil {
		b.waitingAlerts = map[string]time.Time{}
	}
	last, seen := b.waitingAlerts[reason]
	due := !seen || now.Sub(last) >= itemsWaitingAlertEvery
	if due {
		b.waitingAlerts[reason] = now
	}
	b.waitingAlertsMu.Unlock()
	if !due {
		return
	}
	b.alertWarn(alert.KindAccountItemsWaiting,
		"the account service cannot take a usage item today; the minute waits and goes out again",
		map[string]any{"reason": reason, "account": account, "event_id": eventID})
}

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
	if age := b.MaxItemAge; age > 0 {
		days = max(days, int((age+86399)/86400)+1)
	}
	_, err := b.Store.CleanOldRows(ctx, days, b.Now().Unix())
	return err
}

func (b *Broker) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return b.Accounts.ReclaimCheck(ctx, accountID)
}
