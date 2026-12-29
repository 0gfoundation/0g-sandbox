package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
	keyAt                            int64
	keyReadAt                        int64
	markedAt                         int64
}

func (b *Broker) readTripleVerdict(ctx context.Context, accountID, principalID, keyID string, begun int64) error {
	v, err := b.Accounts.Verdict(ctx, accountID, principalID, keyID)
	if err != nil {
		return err
	}
	return b.Store.SetTripleVerdict(ctx, TripleVerdict{
		AccountID: accountID, PrincipalID: principalID, KeyID: keyID,
		Serve: v.Serve, Reason: v.Reason, PayerID: sponsorOf(accountID, v), Scopes: v.Scopes,
		RefreshedAt: begun, WrittenAt: b.Now().Unix(), Cursor: v.Cursor,
	})
}

func (b *Broker) readPayer(ctx context.Context, p payer) error {
	begun := b.Now().Unix()
	if p.address == "" {
		return b.readTripleVerdict(ctx, p.account, p.principal, p.key, begun)
	}
	lookup, cancel := context.WithTimeout(ctx, keyLookupLimit)
	defer cancel()
	var key Key
	var err error
	if IsWalletKeyID(p.key) {
		// What it says about this payer and every other of the wallet's orders is written with the answer.
		key, err = b.lookUpWallet(lookup, p.address, true)
	} else if key, err = b.lookUpKey(lookup, p.address); errors.Is(err, errKeyMarkUnwritten) {
		err = ErrKeyUnknown // its state, below, says that it pays no longer
	}
	if err != nil && !errors.Is(err, ErrKeyUnknown) {
		return err
	}
	pays := err == nil && key.KeyID == p.key && key.AccountID == p.account && key.PrincipalID == p.principal
	if !IsWalletKeyID(p.key) {
		state := KeyState{KeyID: p.key, BegunAt: begun, WrittenAt: b.Now().Unix(), Cursor: key.Cursor}
		if pays {
			state = b.stateOf(key, begun)
		}
		if err := b.Store.SetKeyState(ctx, state); err != nil {
			return fmt.Errorf("%w: %v", errKeyMarkUnwritten, err)
		}
	}
	if !pays {
		return nil
	}
	if key.Verdict == nil {
		return b.readTripleVerdict(ctx, p.account, p.principal, p.key, begun)
	}
	v := *key.Verdict
	return b.Store.SetTripleVerdict(ctx, TripleVerdict{
		AccountID: p.account, PrincipalID: p.principal, KeyID: p.key,
		Serve: v.Serve, Reason: v.Reason, PayerID: sponsorOf(p.account, v), Scopes: v.Scopes,
		RefreshedAt: begun, WrittenAt: b.Now().Unix(), Cursor: key.Cursor,
	})
}

func (b *Broker) stateOf(key Key, begun int64) KeyState {
	now := b.Now().Unix()
	return KeyState{KeyID: key.KeyID, Usable: keyUsableNow(key, now), ExpiresAt: key.ExpiresAt, BegunAt: begun, WrittenAt: now, Cursor: key.Cursor}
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

func (b *Broker) readKeyUsability(ctx context.Context, address string, mayGoByStored bool) (key Key, begun int64, err error) {
	begun = b.Now().Unix()
	key, err = b.lookUpSigner(ctx, address, mayGoByStored, begun)
	if err != nil || IsWalletKeyID(key.KeyID) {
		return key, begun, err
	}
	return key, begun, b.storeNewKeyState(ctx, key, begun)
}

// storeNewKeyState writes what a lookup said about a key when it is not what is stored, though the one that asked has
// left or waits no longer.
func (b *Broker) storeNewKeyState(ctx context.Context, key Key, begun int64) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainWriteTimeout)
	defer cancel()
	state := b.stateOf(key, begun)
	stored, ok, err := b.Store.StoredKeyState(ctx, key.KeyID)
	if err != nil {
		return fmt.Errorf("%w: %v", errKeyMarkUnwritten, err)
	}
	if ok && stored.Usable == state.Usable && stored.ExpiresAt == state.ExpiresAt && stored.MarkedAt == 0 || !ok && state.Usable {
		return nil
	}
	if err := b.Store.SetKeyState(ctx, state); err != nil {
		return fmt.Errorf("%w: %v", errKeyMarkUnwritten, err)
	}
	return nil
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

func keyUsableNow(k Key, now int64) bool {
	hasSandbox := false
	for _, p := range k.Products {
		if p == "sandbox" {
			hasSandbox = true
		}
	}
	return hasSandbox && !k.Suspended && (k.ExpiresAt == 0 || k.ExpiresAt > now)
}

// verdictsOfAnswer is what an answer to a usage report says about the ones whose items it was asked for. It is stored
// with what became of the items: the remainder it names has their charges off already.
func (b *Broker) verdictsOfAnswer(verdicts []Verdict, triples []TripleVerdict, begun int64) []TripleVerdict {
	var out []TripleVerdict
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
			tv.Scopes = v.Scopes
			tv.RefreshedAt = begun
			tv.WrittenAt = b.Now().Unix()
			tv.Cursor = v.Cursor
			out = append(out, tv)
		}
	}
	return out
}

const KindAccountChargesWaiting alert.Kind = "account_charges_waiting"

var (
	chargesWaitQuietly       = 15 * time.Minute
	chargesWaitingAlertEvery = time.Hour
)

func (b *Broker) alertChargesWaiting(ctx context.Context) {
	// The pass may be over because the account service hangs, and that is when somebody has to hear of it.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), drainWriteTimeout)
	defer cancel()
	waiting, err := b.Store.PendingOutboxWaiting(readCtx)
	if err != nil {
		zap.L().Warn("could not read the waiting charges", zap.Error(err))
		return
	}
	if waiting.Minutes == 0 || waiting.Since == 0 || b.Now().Sub(time.Unix(waiting.Since, 0)) <= chargesWaitQuietly {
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
	zap.L().Error("usage minutes have waited for the account service for more than a quarter of an hour",
		zap.Int64("accounts", waiting.Accounts), zap.Int64("minutes", waiting.Minutes),
		zap.Int64("waiting_since", waiting.Since))
	b.alertNow(KindAccountChargesWaiting,
		"usage minutes have waited for the account service for more than a quarter of an hour",
		map[string]any{"accounts": waiting.Accounts, "minutes": waiting.Minutes, "waiting_since": waiting.Since})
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
	end      callEnd
	took     time.Duration
	results  []OutboxResult
	verdicts []TripleVerdict
	charged  []chargedWindow
}

var chargeRetryDefault = 10 * time.Minute

var heldTryAgainSoon = 30 * time.Second

func (b *Broker) chargeRetrySecs() int64 {
	if b.ChargeRetryAfter > 0 {
		return int64(b.ChargeRetryAfter / time.Second)
	}
	return int64(chargeRetryDefault / time.Second)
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
	begun, asked := time.Now(), b.Now().Unix()
	outcomes, verdicts, err := b.Accounts.ReportUsage(callCtx, items)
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
	seenTriple := map[tripleKey]bool{}
	for i := range batch {
		for j := range batch[i].Items {
			it := batch[i].Items[j]
			k := tripleKey{it.AccountID, it.PrincipalID, it.KeyID}
			if !seenTriple[k] {
				seenTriple[k] = true
				triples = append(triples, TripleVerdict{AccountID: it.AccountID, PrincipalID: it.PrincipalID, KeyID: it.KeyID})
			}
		}
	}
	call.verdicts = b.verdictsOfAnswer(verdicts, triples, asked)
	byEventID := map[string]ItemOutcome{}
	for _, oc := range outcomes {
		byEventID[oc.EventID] = oc
	}
	tooOldFor := func(entry OutboxEntry) bool {
		return b.MaxItemAge > 0 && asked-entry.WindowStart > b.MaxItemAge
	}
	for i := range batch {
		entry := batch[i]
		refusedIDs := []string{}
		takenIDs := []string{}
		heldIDs := []string{}
		waiting := false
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
				waiting = true
				continue
			}
			switch oc.Outcome {
			case "applied", "duplicate":
				takenIDs = append(takenIDs, it.EventID)
			case "held": // kept over there and charged to nobody until its operator releases it, so it still waits here
				zap.L().Warn("account held a usage item",
					zap.String("event_id", oc.EventID), zap.String("reason", oc.Reason))
				if !tooOldFor(entry) {
					waiting = true
					heldIDs = append(heldIDs, it.EventID)
					b.alertHeldOnce(entry.AccountID)
					continue
				}
				b.alertNow(alert.KindAccountItemRejected, "a usage item that the account service held for as long as items may wait was written off",
					map[string]any{"account": entry.AccountID, "event_id": oc.EventID, "outcome": oc.Outcome, "reason": oc.Reason})
				refusedIDs = append(refusedIDs, it.EventID)
				refused[it.EventID] = true
			case "rejected", "event_id_collision":
				if reasonWaitsOverThere(oc.Reason) && !tooOldFor(entry) {
					waiting = true
					b.alertItemsWaiting(entry.AccountID, it.EventID, oc.Reason)
					continue
				}
				if reasonWaitsOverThere(oc.Reason) {
					b.alertNow(alert.KindAccountItemRejected, "an item too old for the service to take was refused for its age",
						map[string]any{"account": entry.AccountID, "event_id": oc.EventID, "reason": oc.Reason})
				} else {
					kind := alert.KindAccountItemRejected
					if oc.Outcome == "event_id_collision" {
						kind = alert.KindAccountItemCollision
					}
					b.alertNow(kind, "account refused a usage item; kept and never re-sent unchanged",
						map[string]any{"account": entry.AccountID, "event_id": oc.EventID, "outcome": oc.Outcome, "reason": oc.Reason})
				}
				zap.L().Warn("account refused a usage item; kept and never re-sent unchanged",
					zap.String("account", entry.AccountID), zap.String("event_id", oc.EventID), zap.String("outcome", oc.Outcome), zap.String("reason", oc.Reason))
				refusedIDs = append(refusedIDs, it.EventID)
				refused[it.EventID] = true
			default:
				zap.L().Warn("account returned an unknown outcome",
					zap.String("event_id", oc.EventID), zap.String("outcome", oc.Outcome))
				waiting = true
			}
		}
		switch {
		case waiting:
			call.results = append(call.results, OutboxResult{Seq: entry.Seq,
				RefusedIDs: refusedIDs, TakenIDs: takenIDs, HeldIDs: heldIDs,
				TryAgain: asked + b.chargeRetrySecs(), TryAgainSoon: asked + int64(heldTryAgainSoon/time.Second)})
		case len(takenIDs) > 0:
			call.results = append(call.results, OutboxResult{Seq: entry.Seq, Sent: true,
				RefusedIDs: refusedIDs, TakenIDs: takenIDs})
			call.charged = append(call.charged, chargedWindow{entry: entry, refused: refused})
		default:
			call.results = append(call.results, OutboxResult{Seq: entry.Seq, Poisoned: true, RefusedIDs: refusedIDs})
		}
	}
	settled := 0
	for _, r := range call.results {
		if r.Sent || r.Poisoned {
			settled++
		}
	}
	if settled < len(batch) {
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
		maps.DeleteFunc(b.waitingAlerts, func(_ string, at time.Time) bool { return now.Sub(at) >= itemsWaitingAlertEvery })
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
		maps.DeleteFunc(b.heldAlerts, func(_ string, at int64) bool { return now-at >= int64(heldAlertEveryAccount/time.Second) })
		b.heldAlerts[account] = now
	}
	b.heldAlertsMu.Unlock()
	if due {
		b.alertNow(alert.KindAccountItemHeld, "the account service holds usage items back: they are charged to nobody until its operator releases them, and count against the account's money here",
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
	if err := b.dropStaleLastKeys(ctx); err != nil {
		return err
	}
	_, err := b.Store.CleanOldRows(ctx, days, b.Now().Unix())
	return err
}

func (b *Broker) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return b.Accounts.ReclaimCheck(ctx, accountID)
}
