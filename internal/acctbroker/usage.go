package acctbroker

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"math/bits"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
)

type StoredWindow struct {
	SandboxID   string
	WindowStart int64
	ItemJSON    []byte
}

type storedTriple struct {
	serve       bool
	reason      string
	refreshedAt int64
	payerID     string // the sponsor, "" while the account pays for itself
	scopes      []Scope
}

type storedKey struct {
	usable    bool
	expiresAt int64 // 0: never
	markedAt  int64 // since when something about it has to be read again; 0: nothing
	readAt    int64 // when it was read last
}

// uncertainSince is since when nobody knows whether a key may still pay, 0 when that is known. No event tells that a
// wallet has another user, so what is known of a wallet is as old as its last reading.
func (k storedKey) uncertainSince(keyID string) int64 {
	if IsWalletKeyID(keyID) {
		return k.readAt
	}
	return k.markedAt
}

const windowGraceSecs = 120

const (
	skuCPU  = "cpu"
	skuMem  = "mem"
	skuDisk = "disk"
)

// The releases before these names wrote sandbox.cpu, sandbox.mem and
// sandbox.disk.
const olderSKUPrefix = "sandbox."

const reportMaxAge = 6*time.Hour + 10*time.Minute

type snapshot struct {
	orders         map[string]*Order // by id
	windows        map[string]StoredWindow
	triples        map[[3]string]storedTriple
	keys           map[string]storedKey // by key id; none when nothing was stored yet
	closedAccepted map[string]bool
	stops          map[string][]timeSpan // by order: the stops that a start has ended
	firstListedAt  *int64
}

func eventID(providerAppID, sandboxID, sku string, windowStart int64) string {
	h := sha256.Sum256([]byte("sandbox|" + providerAppID + "|" + sandboxID + "|" + sku + "|" + strconv.FormatInt(windowStart, 10)))
	return hex.EncodeToString(h[:])
}

func (b *Broker) queueLeftoverDelete(ctx context.Context, snap *snapshot, providerAppID string, item *UsageItem, now int64, capAlerted map[string]bool) {
	if item.OrderID == "" || item.SandboxID == "" || !validSandboxID(item.SandboxID) {
		return
	}
	o := snap.orders[item.OrderID]
	if o == nil || o.ProviderAppID != providerAppID || o.AccountID != item.AccountID || o.State != OrderAbandoned {
		return
	}
	queued, err := b.Store.ProviderDeletesQueuedForOrder(ctx, o.ID)
	if err != nil {
		zap.L().Warn("could not count the deletes queued for a leftover order",
			zap.String("order", o.ID), zap.Error(err))
		return
	}
	if queued >= maxLeftoverDeletes {
		if !capAlerted[o.ID] {
			capAlerted[o.ID] = true
			b.alertWarn(alert.KindLeftoverDeleteCap, "a report named more leftover sandboxes for one order than the broker queues",
				map[string]any{"order": o.ID, "provider": providerAppID, "queued": queued})
		}
		return
	}
	payload, err := json.Marshal(map[string]any{
		"account_id":   o.AccountID,
		"principal_id": o.PrincipalID,
		"key_id":       o.KeyID,
	})
	if err != nil {
		return
	}
	if err := b.Store.EnqueueProviderDelete(ctx, o.ID, providerAppID, item.SandboxID, payload, now); err != nil {
		zap.L().Warn("could not queue the delete of a leftover sandbox",
			zap.String("order", o.ID), zap.String("sandbox", item.SandboxID), zap.Error(err))
	}
}

func findOrder(snap *snapshot, providerAppID string, item *UsageItem) *Order {
	o := snap.orders[item.OrderID]
	if o == nil || o.SandboxID != item.SandboxID || o.ProviderAppID != providerAppID || o.AccountID != item.AccountID {
		return nil
	}
	return o
}

// judge is what the provider has to do with a sandbox as things stand now, and
// whether the minute that it reports is one to bill.
func (b *Broker) judge(sums *waitingSums, snap *snapshot, order *Order, item *UsageItem, windowStart, now int64) (answer ItemAnswer, billable bool) {
	stop := func(reason string) (ItemAnswer, bool) { return ItemAnswer{Verdict: "stop", Reason: reason}, false }
	_, again := snap.windows[item.SandboxID]
	switch {
	case order == nil || order.SandboxID == "" || order.CreatedAt > windowStart+60+windowGraceSecs:
		return stop("unknown_order")
	case order.State == OrderAbandoned || order.State == OrderPlacing ||
		order.ClosedAt > 0 && (snap.closedAccepted[item.SandboxID] && !again || windowStart > order.ClosedAt+windowGraceSecs):
		return stop("order_closed")
	case order.CPU != item.CPU || order.MemGB != item.MemGB || order.DiskGB != item.DiskGB,
		item.RunSecs < 0 || item.RunSecs > 60, !rateInRange(&order.Rate):
		return stop("spec_mismatch")
	}
	answer = b.tripleAnswer(sums, snap, order, now)
	if stopInForce(order) && answer.Verdict == "continue" && item.RunSecs > 0 {
		answer = ItemAnswer{Verdict: "stop", Reason: "stop_asked"}
	}
	return answer, true
}

func (b *Broker) HandleUsage(ctx context.Context, providerAppID string, raw []byte) (int, []byte, map[string]ItemAnswer, []AccountItem, error) {
	lockAny, _ := b.reportLocks.LoadOrStore(providerAppID, &sync.Mutex{})
	lock := lockAny.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()
	now := b.Now().Unix()
	var report UsageReport
	if err := strictDecode(raw, &report); err != nil {
		return http.StatusBadRequest, statusBody(http.StatusBadRequest), nil, nil, nil
	}
	if report.WindowStart%60 != 0 || report.WindowEnd != report.WindowStart+60 {
		return http.StatusBadRequest, statusBody(http.StatusBadRequest), nil, nil, nil
	}
	if report.WindowEnd > now+5 {
		return http.StatusTooEarly, statusBody(http.StatusTooEarly), nil, nil, nil
	}
	seen := map[string]bool{}
	for i := range report.Items {
		if report.Items[i].SandboxID != "" {
			if seen[report.Items[i].SandboxID] {
				return http.StatusBadRequest, statusBody(http.StatusBadRequest), nil, nil, nil
			}
			seen[report.Items[i].SandboxID] = true
		}
	}
	_ = providerAppID
	if now-int64(reportMaxAge/time.Second) > report.WindowStart {
		return http.StatusBadRequest, statusBody(http.StatusBadRequest), nil, nil, nil
	}
	namedOrderIDs := make([]string, 0, len(report.Items))
	seenOrderIDs := map[string]bool{}
	for i := range report.Items {
		if report.Items[i].OrderID != "" && !seenOrderIDs[report.Items[i].OrderID] {
			seenOrderIDs[report.Items[i].OrderID] = true
			namedOrderIDs = append(namedOrderIDs, report.Items[i].OrderID)
		}
	}
	sandboxIDs := make([]string, 0, len(seen))
	for id := range seen {
		sandboxIDs = append(sandboxIDs, id)
	}
	snap, err := b.Store.UsageSnapshot(ctx, providerAppID, report.WindowStart, namedOrderIDs, sandboxIDs)
	if err != nil {
		return http.StatusInternalServerError, nil, nil, nil, err
	}
	if len(report.Items) > 0 && (snap.firstListedAt == nil || *snap.firstListedAt == 0 || report.WindowEnd+windowGraceSecs < *snap.firstListedAt) {
		return http.StatusBadRequest, statusBody(http.StatusBadRequest), nil, nil, nil
	}
	answers := map[string]ItemAnswer{}
	billed := []AccountItem{}
	capAlerted := map[string]bool{}
	sums := &waitingSums{ctx: ctx}
	var newWindows []windowRow
	for i := range report.Items {
		item := report.Items[i]
		itemJSON, err := json.Marshal(item)
		if err != nil {
			return http.StatusInternalServerError, nil, nil, nil, err
		}
		order := findOrder(snap, providerAppID, &item)
		answer, billable := b.judge(sums, snap, order, &item, report.WindowStart, now)
		if sums.err != nil {
			return http.StatusInternalServerError, nil, nil, nil, sums.err
		}
		answers[item.SandboxID] = answer
		if stored, ok := snap.windows[item.SandboxID]; ok {
			// Billed once, and answered as things stand now: what was started since must not be stopped.
			if string(stored.ItemJSON) != string(itemJSON) {
				b.alertWarn(alert.KindIdempotencyConflict, "usage idempotency conflict: different numbers for the same window",
					map[string]any{"provider": providerAppID, "sandbox": item.SandboxID,
						"window_start": report.WindowStart})
				zap.L().Warn("usage idempotency conflict: different numbers for the same window",
					zap.String("provider", providerAppID), zap.String("sandbox", item.SandboxID),
					zap.Int64("window_start", report.WindowStart))
			}
			continue
		}
		if answer.Reason == "unknown_order" {
			b.queueLeftoverDelete(ctx, snap, providerAppID, &item, now, capAlerted)
		}
		var items []AccountItem
		newReason := ""
		var micros int64
		if billable {
			billedItem := item
			billedItem.RunSecs = min(item.RunSecs, 60-notCharged(order, snap.stops[order.ID], report.WindowStart))
			items = b.accountItems(providerAppID, order, &billedItem, report.WindowStart, report.WindowEnd)
			for _, it := range items {
				micros += it.AmountMicros
			}
			if answer.Verdict == "stop" && answer.Reason != "" && answer.Reason != order.StopReason &&
				report.WindowStart >= max(order.StartedAt, order.CreatedAt)-60 {
				newReason = answer.Reason
			}
		}
		ansJSON, _ := json.Marshal(answer)
		itemsJSON, _ := json.Marshal(items)
		row := windowRow{AccountID: orderAccount(order), SandboxID: item.SandboxID, WindowStart: report.WindowStart,
			PrincipalID: orderPrincipal(order), KeyID: orderKeyID(order), Micros: micros,
			ItemJSON: itemJSON, AnswerJSON: ansJSON, AccountItems: itemsJSON, RunSecs: item.RunSecs, ReceivedAt: now,
			StopReasonOrderID: orderIDIf(order, newReason), StopReason: newReason}
		if answer.Verdict == "stop" {
			row.AnsweredStop = true
			if billable {
				row.StopOrderID = order.ID
			}
		}
		if item.Closed && billable {
			row.ItemClosed = true
			if order.State == OrderOpen {
				row.CloseOrderID = order.ID
				row.CloseAt = report.WindowEnd
			}
		}
		newWindows = append(newWindows, row)
	}
	stored := newWindows
	if len(newWindows) > 0 {
		rowsOut, err := b.Store.InsertUsageWindowsBatch(ctx, providerAppID, newWindows)
		if err != nil {
			return http.StatusInternalServerError, nil, nil, nil, err
		}
		stored = rowsOut
	}
	billed = []AccountItem{}
	for i := range stored {
		if stored[i].AlertStopCap {
			b.alertWarn(alert.KindProviderIgnoresStop, "a provider keeps reporting run seconds after a stop",
				map[string]any{"order": stored[i].StopOrderID, "provider": providerAppID, "sandbox": stored[i].SandboxID})
		}
		if len(stored[i].AccountItems) > 0 {
			var its []AccountItem
			if err := json.Unmarshal(stored[i].AccountItems, &its); err != nil {
				return http.StatusInternalServerError, nil, nil, nil, err
			}
			billed = append(billed, its...)
		}
	}
	resp := writeJSON(http.StatusOK, map[string]any{"sandboxes": answers})
	return http.StatusOK, resp, answers, billed, nil
}

func orderAccount(o *Order) string {
	if o == nil {
		return ""
	}
	return o.AccountID
}

func orderPrincipal(o *Order) string {
	if o == nil {
		return ""
	}
	return o.PrincipalID
}

func orderKeyID(o *Order) string {
	if o == nil {
		return ""
	}
	return o.KeyID
}

// notCharged is how many seconds of a window are off the bill: those before the
// create, and those that its stops, the ones that a start has ended and the one
// in force, and its close keep off it.
func notCharged(o *Order, endedStops []timeSpan, windowStart int64) int64 {
	spans := append(slices.Clone(endedStops), timeSpan{0, o.CreatedAt})
	if stopInForce(o) {
		spans = append(spans, timeSpan{stopCountsFrom(o), math.MaxInt64})
	}
	if o.State == OrderClosed && o.ClosedAt > 0 {
		spans = append(spans, timeSpan{countsFrom(o, o.ClosedAt), math.MaxInt64})
	}
	var seconds uint64
	for _, s := range spans {
		for sec := max(s.from-windowStart, 0); sec < min(s.to-windowStart, 60); sec++ {
			seconds |= 1 << sec
		}
	}
	return int64(bits.OnesCount64(seconds))
}

func orderIDIf(o *Order, reason string) string {
	if o == nil || reason == "" {
		return ""
	}
	return o.ID
}

func (b *Broker) accountStaleSecs() int64 {
	if b.AccountStaleSecs > 0 {
		return b.AccountStaleSecs
	}
	return AccountStaleSecsDefault
}

func (b *Broker) tripleAnswer(sums *waitingSums, snap *snapshot, order *Order, now int64) ItemAnswer {
	staleFor := int64(0)
	if ks, known := snap.keys[order.KeyID]; known && (!ks.usable || ks.expiresAt > 0 && ks.expiresAt <= now) {
		return ItemAnswer{Verdict: "stop", Reason: "key_unusable"}
	} else if since := ks.uncertainSince(order.KeyID); known && since > 0 {
		staleFor = now - since
	}
	key := [3]string{order.AccountID, order.PrincipalID, order.KeyID}
	st, ok := snap.triples[key]
	if !ok || now-st.refreshedAt > b.accountStaleSecs() || staleFor > b.accountStaleSecs() {
		return ItemAnswer{Verdict: "stop", Reason: "account_unreachable"}
	}
	if !st.serve {
		return ItemAnswer{Verdict: "stop", Reason: st.reason}
	}
	if reason, used := b.usedUpByWaiting(sums, st.scopes, st.payerID, order.AccountID); used {
		return ItemAnswer{Verdict: "stop", Reason: reason}
	}
	return ItemAnswer{Verdict: "continue"}
}

// usedUpByWaiting says whether the charges that wait come to all that one of the scopes had left, and what a stop for
// it is called.
func (b *Broker) usedUpByWaiting(sums *waitingSums, scopes []Scope, payerID, accountID string) (reason string, used bool) {
	for i := range scopes {
		if scopes[i].LeftMicros != nil && b.scopeLeftAfterWaiting(sums, scopes[i], payerID, accountID) == 0 {
			return scopeStopReason(scopes[i].Kind), true
		}
	}
	return "", false
}

type waitKey struct{ kind, id string }

type waitingSums struct {
	ctx    context.Context
	loaded bool
	byKey  map[waitKey]int64
	err    error
}

func (b *Broker) waitingLoad(sums *waitingSums) {
	if sums.loaded {
		return
	}
	sums.loaded = true
	groups, err := b.Store.WaitingChargesByTriple(sums.ctx)
	if err != nil {
		sums.err = err
		return
	}
	byKey := make(map[waitKey]int64, len(groups)*4)
	for i := range groups {
		g := &groups[i]
		byKey[waitKey{"payer", g.PayerID}] += g.Micros
		byKey[waitKey{"account", g.AccountID}] += g.Micros
		byKey[waitKey{"principal", g.PrincipalID}] += g.Micros
		byKey[waitKey{"key", g.KeyID}] += g.Micros
	}
	sums.byKey = byKey
}

func (b *Broker) waitingOf(sums *waitingSums, kind, id string) int64 {
	if id == "" || sums == nil {
		return 0
	}
	b.waitingLoad(sums)
	if sums.err != nil {
		return 0
	}
	if kind == "sponsorship" {
		kind = "account"
	}
	return sums.byKey[waitKey{kind, id}]
}

func waitingScopeID(kind, scopeID, payerID, accountID string) string {
	switch kind {
	case "payer":
		return cmp.Or(scopeID, payerID, accountID)
	case "sponsorship", "account":
		return accountID
	}
	return scopeID
}

func (b *Broker) scopeLeftAfterWaiting(sums *waitingSums, sc Scope, payerID, accountID string) int64 {
	return max(*sc.LeftMicros-b.waitingOf(sums, sc.Kind, waitingScopeID(sc.Kind, sc.ID, payerID, accountID)), 0)
}

func scopeStopReason(kind string) string {
	switch kind {
	case "payer":
		return "no_funds"
	case "sponsorship":
		return "sponsor_cap"
	case "account":
		return "account_budget"
	case "principal":
		return "principal_budget"
	case "key":
		return "key_budget"
	}
	return ""
}

func (b *Broker) accountItems(providerAppID string, order *Order, item *UsageItem, windowStart, windowEnd int64) []AccountItem {
	cpuQty, memQty, diskQty := appauth.WindowQuantities(item.CPU, item.MemGB, item.DiskGB, item.RunSecs, item.Present)
	out := []AccountItem{}
	mk := func(sku, unit string, qty, rate int64) {
		if qty == 0 {
			return
		}
		amount, ok := checkedAmount(qty, rate)
		if !ok {
			zap.L().Warn("usage amount overflows; item refused",
				zap.String("provider", providerAppID), zap.String("sandbox", item.SandboxID),
				zap.String("sku", sku), zap.Int64("quantity_micros", qty), zap.Int64("rate_micros", rate))
			return
		}
		out = append(out, AccountItem{
			EventID:        eventID(providerAppID, item.SandboxID, sku, windowStart),
			WindowStart:    windowStart,
			WindowEnd:      windowEnd,
			AccountID:      order.AccountID,
			PrincipalID:    order.PrincipalID,
			KeyID:          order.KeyID,
			SKU:            sku,
			Unit:           unit,
			QuantityMicros: qty,
			RateMicros:     rate,
			AmountMicros:   amount,
			ProviderMicros: amount,
			ProviderID:     providerAppID,
			Resource:       item.SandboxID,
		})
	}
	mk(skuCPU, "1000 cpu-seconds", cpuQty, order.Rate.CPUKSecMicros)
	mk(skuMem, "1000 GB-seconds", memQty, order.Rate.MemGBKSecMicros)
	mk(skuDisk, "1000 GB-minutes", diskQty, order.Rate.DiskGBKMinMicros)
	return out
}
