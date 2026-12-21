package acctbroker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"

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

type snapshot struct {
	orders        []Order
	windows       map[string]StoredWindow
	triples       map[[3]string]storedTriple
	keyUnusable   map[string]bool
	firstListedAt *int64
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
	maxAge := b.MaxItemAge
	if maxAge == 0 {
		maxAge = 21600
	}
	if now-maxAge > report.WindowStart {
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
	snap, err := b.Store.UsageSnapshot(ctx, providerAppID, report.WindowStart, namedOrderIDs)
	if err != nil {
		return http.StatusInternalServerError, nil, nil, nil, err
	}
	if snap.firstListedAt == nil || *snap.firstListedAt == 0 || report.WindowStart < *snap.firstListedAt {
		return http.StatusBadRequest, statusBody(http.StatusBadRequest), nil, nil, nil
	}
	answers := map[string]ItemAnswer{}
	billed := []AccountItem{}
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
		case order == nil || order.SandboxID == "" || item.SandboxID == "" || order.OpenedAt > report.WindowEnd:
			answer = ItemAnswer{Verdict: "stop", Reason: "unknown_order"}
		case (order.ClosedAt > 0 && order.ClosedAt <= report.WindowStart) || order.State == OrderAbandoned || order.State == OrderPlacing:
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
		var stopUpdate int64
		if billable && order != nil {
			answer = b.tripleAnswer(ctx, snap, order, now)
			stopUpdate = order.StopCount
			if answer.Verdict == "continue" {
				stopUpdate = 0
			} else if item.RunSecs > 0 {
				stopUpdate = order.StopCount + 1
				if stopUpdate == 6 {
					b.alertWarn(alert.KindProviderIgnoresStop, "a provider keeps reporting run seconds after a stop",
						map[string]any{"order": order.ID, "provider": providerAppID, "sandbox": item.SandboxID})
				}
				if stopUpdate > 5 {
					item.RunSecs = 0
				}
			}
		}
		var items []AccountItem
		if billable && order != nil {
			items = b.accountItems(providerAppID, order, &item, report.WindowStart, report.WindowEnd)
			billed = append(billed, items...)
		}
		answers[item.SandboxID] = answer
		ansJSON, _ := json.Marshal(answer)
		itemsJSON, _ := json.Marshal(items)
		row := windowRow{AccountID: orderAccount(order), SandboxID: item.SandboxID, WindowStart: report.WindowStart,
			ItemJSON: itemJSON, AnswerJSON: ansJSON, AccountItems: itemsJSON}
		if billable && order != nil && stopUpdate != order.StopCount {
			row.StopOrderID = order.ID
			row.StopCount = stopUpdate
		}
		if item.Closed && billable && order != nil && order.State == OrderOpen {
			row.CloseOrderID = order.ID
			row.CloseAt = report.WindowEnd
		}
		newWindows = append(newWindows, row)
	}
	if len(newWindows) > 0 {
		if err := b.Store.InsertUsageWindowsBatch(ctx, providerAppID, newWindows); err != nil {
			return http.StatusInternalServerError, nil, nil, nil, err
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

func (b *Broker) tripleAnswer(ctx context.Context, snap *snapshot, order *Order, now int64) ItemAnswer {
	key := [3]string{order.AccountID, order.PrincipalID, order.KeyID}
	if st, ok := snap.triples[key]; ok && now-st.refreshedAt > 300 {
		if v, err := b.Accounts.Verdict(ctx, order.AccountID, order.PrincipalID, order.KeyID); err == nil {
			st = storedTriple{serve: v.Serve, reason: v.Reason, refreshedAt: now}
			snap.triples[key] = st
			tv := TripleVerdict{AccountID: order.AccountID, PrincipalID: order.PrincipalID, KeyID: order.KeyID,
				Serve: v.Serve, Reason: v.Reason, RefreshedAt: now}
			if err := b.Store.SetTripleVerdict(ctx, tv); err != nil {
				zap.L().Warn("could not persist a refreshed triple verdict", zap.Error(err))
			}
		}
	}
	if st, ok := snap.triples[key]; ok && !st.serve {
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
