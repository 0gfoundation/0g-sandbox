package acctbroker

import (
	"context"
	"time"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"
)

type StoredWindow struct {
	SandboxID    string
	WindowStart  int64
	ItemJSON     []byte
	AnswerJSON   []byte
	AccountItems []byte
}

type storedTriple struct {
	serve       bool
	reason      string
	refreshedAt int64
}

const windowGraceSecs = 120

const reportMaxAge = 6*time.Hour + 10*time.Minute

type snapshot struct {
	orders         []Order
	windows        map[string]StoredWindow
	triples        map[[3]string]storedTriple
	keyUnusable    map[string]bool
	closedAccepted map[string]bool
	firstListedAt  *int64
}

func eventID(providerAppID, sandboxID, sku string, windowStart int64) string {
	h := sha256.Sum256([]byte("sandbox|" + providerAppID + "|" + sandboxID + "|" + sku + "|" + strconv.FormatInt(windowStart, 10)))
	return hex.EncodeToString(h[:])
}

func (w StoredWindow) Answer() ItemAnswer {
	var a ItemAnswer
	json.Unmarshal(w.AnswerJSON, &a)
	return a
}

func (b *Broker) queueLeftoverDelete(ctx context.Context, snap *snapshot, providerAppID string, item *UsageItem, now int64, capAlerted map[string]bool) {
	if item.OrderID == "" || item.SandboxID == "" || !validSandboxID(item.SandboxID) {
		return
	}
	for j := range snap.orders {
		o := &snap.orders[j]
		if o.ID != item.OrderID || o.ProviderAppID != providerAppID || o.AccountID != item.AccountID || o.State != OrderAbandoned {
			continue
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
		return
	}
}

func findOrder(snap *snapshot, providerAppID string, item *UsageItem) *Order {
	for j := range snap.orders {
		o := &snap.orders[j]
		if o.SandboxID == item.SandboxID && o.ProviderAppID == providerAppID && o.ID == item.OrderID && o.AccountID == item.AccountID {
			return o
		}
	}
	return nil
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
	var newWindows []windowRow
	for i := range report.Items {
		item := report.Items[i]
		itemJSON, err := json.Marshal(item)
		if err != nil {
			return http.StatusInternalServerError, nil, nil, nil, err
		}
		if stored, ok := snap.windows[item.SandboxID]; ok {
			answers[item.SandboxID] = stored.Answer()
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
		order := findOrder(snap, providerAppID, &item)
		answer := ItemAnswer{Verdict: "continue"}
		billable := false
		switch {
		case order == nil || order.SandboxID == "" || item.SandboxID == "" || order.CreatedAt > report.WindowEnd+windowGraceSecs:
			answer = ItemAnswer{Verdict: "stop", Reason: "unknown_order"}
			b.queueLeftoverDelete(ctx, snap, providerAppID, &item, now, capAlerted)
		case (order.State == OrderAbandoned || order.State == OrderPlacing) ||
			(order.ClosedAt > 0 && (snap.closedAccepted[item.SandboxID] ||
				report.WindowStart > order.ClosedAt+windowGraceSecs)):
			answer = ItemAnswer{Verdict: "stop", Reason: "order_closed"}
		case order.CPU != item.CPU || order.MemGB != item.MemGB || order.DiskGB != item.DiskGB:
			answer = ItemAnswer{Verdict: "stop", Reason: "spec_mismatch"}
		case item.RunSecs < 0 || item.RunSecs > 60:
			answer = ItemAnswer{Verdict: "stop", Reason: "spec_mismatch"}
		case !rateInRange(&order.Rate):
			answer = ItemAnswer{Verdict: "stop", Reason: "spec_mismatch"}
		default:
			billable = true
		}
		var items []AccountItem
		if billable && order != nil {
			answer = b.tripleAnswer(snap, order, now)
			billedItem := item
			if allowed := 60 - runNotCharged(order, report.WindowStart, report.WindowEnd); allowed < 60 && billedItem.RunSecs > allowed {
				billedItem.RunSecs = max(allowed, 0)
			}
			if order.State == OrderClosed && order.ClosedAt > 0 && billedItem.RunSecs > 0 {
				allowed := order.ClosedAt - report.WindowStart
				if allowed < 0 {
					allowed = 0
				}
				if allowed > 60 {
					allowed = 60
				}
				if billedItem.RunSecs > allowed {
					billedItem.RunSecs = allowed
				}
			}
			items = b.accountItems(providerAppID, order, &billedItem, report.WindowStart, report.WindowEnd)
		}
		newReason := ""
		if billable && order != nil {
			if stopInForce(order) && answer.Verdict == "continue" && item.RunSecs > 0 {
				answer = ItemAnswer{Verdict: "stop", Reason: "stop_asked"}
			}
			if answer.Verdict == "stop" && answer.Reason != "" && answer.Reason != order.StopReason &&
				report.WindowStart >= max(order.StartedAt, order.CreatedAt)-60 {
				newReason = answer.Reason
			}
		}
		answers[item.SandboxID] = answer
		ansJSON, _ := json.Marshal(answer)
		itemsJSON, _ := json.Marshal(items)
		row := windowRow{AccountID: orderAccount(order), SandboxID: item.SandboxID, WindowStart: report.WindowStart,
			ItemJSON: itemJSON, AnswerJSON: ansJSON, AccountItems: itemsJSON, RunSecs: item.RunSecs,
			StopReasonOrderID: orderIDIf(order, newReason), StopReason: newReason}
		if answer.Verdict == "stop" {
			row.AnsweredStop = true
			if billable && order != nil {
				row.StopOrderID = order.ID
			}
		}
		if item.Closed && billable && order != nil && order.State == OrderOpen {
			row.CloseOrderID = order.ID
			row.CloseAt = report.WindowEnd
		}
		if item.Closed && billable && order != nil {
			row.ItemClosed = true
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

// runNotCharged is how many seconds a window shares with [stop_asked_at, started_at):
// the end is open while a stop is in force, and a start in the same second closes it.
func runNotCharged(o *Order, windowStart, windowEnd int64) int64 {
	if o == nil || o.StopAskedAt <= 0 {
		return 0
	}
	from := max(o.StopAskedAt, windowStart)
	to := windowEnd
	if o.StartedAt >= o.StopAskedAt {
		to = min(o.StartedAt, windowEnd)
	}
	if to <= from {
		return 0
	}
	return to - from
}

func orderIDIf(o *Order, reason string) string {
	if o == nil || reason == "" {
		return ""
	}
	return o.ID
}

func (b *Broker) tripleAnswer(snap *snapshot, order *Order, now int64) ItemAnswer {
	key := [3]string{order.AccountID, order.PrincipalID, order.KeyID}
	st, ok := snap.triples[key]
	if !ok || now-st.refreshedAt > verdictStaleSecs {
		return ItemAnswer{Verdict: "stop", Reason: "account_unreachable"}
	}
	if !st.serve {
		return ItemAnswer{Verdict: "stop", Reason: st.reason}
	}
	if snap.keyUnusable[order.KeyID] {
		return ItemAnswer{Verdict: "stop", Reason: "key_unusable"}
	}
	return ItemAnswer{Verdict: "continue"}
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
	mk("sandbox.cpu", "1000 cpu-seconds", cpuQty, order.Rate.CPUKSecMicros)
	mk("sandbox.mem", "1000 GB-seconds", memQty, order.Rate.MemGBKSecMicros)
	mk("sandbox.disk", "1000 GB-minutes", diskQty, order.Rate.DiskGBKMinMicros)
	return out
}
