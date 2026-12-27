package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"net/http"
	"testing/synctest"
)

func TestK8RefusedClosedItemKeepsOrderOpen(t *testing.T) {
	f := newUsageFixture(t)
	raw, _ := json.Marshal(map[string]any{
		"window_start": 1800000000 - 60,
		"window_end":   1800000000,
		"items": []map[string]any{
			{"sandbox_id": "sbx-2", "order_id": "ord-2", "account_id": "acc-2", "cpu": 9, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": true},
		},
	})
	code, _, _, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("handle usage %d %v", code, err)
	}
	order, err := f.store.GetOrder(context.Background(), "ord-2")
	if err != nil {
		t.Fatal(err)
	}
	if order.State != OrderOpen {
		t.Fatalf("a refused closed item closed the order: state = %s", order.State)
	}
	raw2, _ := json.Marshal(map[string]any{
		"window_start": 1800000000 - 120,
		"window_end":   1800000000 - 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-2", "order_id": "ord-2", "account_id": "acc-2", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 60, "present": true, "closed": true},
		},
	})
	code2, _, _, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw2)
	if err != nil || code2 != 200 {
		t.Fatalf("handle usage accepted closed: %d %v", code2, err)
	}
	order, _ = f.store.GetOrder(context.Background(), "ord-2")
	if order.State != OrderClosed {
		t.Fatalf("an accepted closed item did not close the order: state = %s", order.State)
	}
}

func TestK8WindowEndFarAheadAnswers425(t *testing.T) {
	f := newUsageFixture(t)
	raw := []byte(`{"window_start":1800000000,"window_end":1800000060,"items":[]}`)
	code, respBody, _, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	_ = respBody
	if code != http.StatusTooEarly {
		t.Fatalf("window_end 10 minutes ahead: code %d, want 425", code)
	}
}

func TestL1CAnItemWithoutOutcomeLeavesOnlyItsWindowPending(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	store, br := l1Broker(t, []string{"acc-1", "acc-2"}, svc, alert.Nop{}, clock)
	first := l1ReportMinute(t, br, now-120, "acc-1", "acc-2")
	second := l1ReportMinute(t, br, now-60, "acc-1", "acc-2")
	svc.drop[first[0].EventID] = true
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := l1Pending(t, store, "acc-1"); got != 1 {
		t.Fatalf("acc-1 pending = %d, want 1: only the unanswered window waits", got)
	}
	if got := l1Pending(t, store, "acc-2"); got != 0 {
		t.Fatalf("acc-2 pending = %d, want 0", got)
	}
	ctx := context.Background()
	var charged int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE charged=1 AND sandbox_id='sbx-acc-1' AND window_start=?`, now-60).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if charged != 1 {
		t.Fatalf("the window after the unanswered one was not charged: %d", charged)
	}
	sent := svc.callEventCount()
	if sent[first[0].EventID] != 1 {
		t.Fatalf("the unanswered item was sent %d times in pass 1, want 1", sent[first[0].EventID])
	}
	for _, it := range second {
		if it.AccountID != "acc-1" {
			continue
		}
		if n := sent[it.EventID]; n == 0 {
			t.Fatal("a window after the unanswered one was not sent in the same pass")
		}
	}
	svc.resetCalls()
	now += 700
	if err := br.DrainOutbox(ctx, 100); err != nil {
		t.Fatal(err)
	}
	sent = svc.callEventCount()
	if sent[first[0].EventID] != 1 {
		t.Fatalf("the unanswered item was sent %d times after its ten minutes, want once more", sent[first[0].EventID])
	}
	for _, it := range second {
		if it.AccountID != "acc-1" {
			continue
		}
		if n := sent[it.EventID]; n != 0 {
			t.Fatalf("an already charged window was sent again in pass 2")
		}
	}
	svc.drop[first[0].EventID] = false
	now += 700
	if err := br.DrainOutbox(ctx, 100); err != nil {
		t.Fatal(err)
	}
	if got := l1Pending(t, store, "acc-1"); got != 0 {
		t.Fatalf("after the outcome returns: acc-1 pending = %d", got)
	}
}

func TestL1DAnUnknownOutcomeLeavesOnlyItsWindowPending(t *testing.T) {
	now := int64(1800000000 / 60 * 60)
	clock := func() time.Time { return time.Unix(now, 0) }
	svc := l1Service(clock)
	store, br := l1Broker(t, []string{"acc-1", "acc-2"}, svc, alert.Nop{}, clock)
	first := l1ReportMinute(t, br, now-120, "acc-1", "acc-2")
	l1ReportMinute(t, br, now-60, "acc-1", "acc-2")
	svc.unknown[first[0].EventID] = true
	if err := br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := l1Pending(t, store, "acc-1"); got != 1 {
		t.Fatalf("acc-1 pending = %d, want 1: only the unknown-outcome window waits", got)
	}
	if got := l1Pending(t, store, "acc-2"); got != 0 {
		t.Fatalf("acc-2 pending = %d, want 0", got)
	}
	var charged int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM usage_windows WHERE charged=1 AND sandbox_id='sbx-acc-1' AND window_start=?`, now-60).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if charged != 1 {
		t.Fatalf("the window after the unknown outcome was not charged: %d", charged)
	}
}

func TestM3ACallThatFailsIsTriedWithHalfOfItsItems(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, store := k1OpenStore(t)
		defer store.Close()
		sizes := []int{}
		svc := m1NewService(&m1Account{id: "acc", sandboxes: 1, call: func(_, items int) (time.Duration, m1End) {
			sizes = append(sizes, items)
			return time.Duration(items) * 1100 * time.Millisecond, m1Answers
		}})
		br := &Broker{Store: store, AppID: "broker-1", Accounts: svc, MaxItemAge: 3600, ReportItemsPerCall: 48, Now: time.Now, Alerter: &l1Alerter{}}
		for m := 0; m < 100; m++ {
			k1InsertWindow(t, store, "prov-1", fmt.Sprintf("sbx-%d", m), "acc", svc.start.Unix()-60, k1Pending, [][2]int64{{1, 1}, {2, 2}, {3, 3}}, false)
		}
		for pass := 0; pass < 60 && l1Pending(t, store, "acc") > 0; pass++ {
			_ = br.DrainOutbox(context.Background(), 1000)
		}
		if got := l1Pending(t, store, "acc"); got != 0 || svc.charged["acc"] != 300 {
			t.Fatalf("%d minutes wait, %d of 300 items charged", got, svc.charged["acc"])
		}
		if got := fmt.Sprint(sizes[:3]); got != "[48 24 12]" {
			t.Fatalf("the first calls carried %v, want half each time until one is answered", got)
		}
		// Thirteen items fit into the time limit.
		failed := 0
		for _, n := range sizes {
			if n > 13 {
				failed++
			}
		}
		if len(sizes) > 50 || failed > 15 {
			t.Fatalf("%d calls, %d of them too large: %v", len(sizes), failed, sizes)
		}
	})
}

func TestR4TenGBSixtyWindowsBill600MicroUSD(t *testing.T) {
	f := r4P1Fixture(t)
	now := f.br.Now().Unix()
	diskSum := int64(0)
	var firstDisk *AccountItem
	for i := 0; i < 60; i++ {
		windowStart := now - 3600 + 60*int64(i)
		if windowStart%60 != 0 {
			t.Fatalf("test window %d not aligned", windowStart)
		}
		for _, it := range r4P1WindowReport(t, f.br, windowStart) {
			if it.SKU == "disk" {
				if firstDisk == nil {
					firstDisk = &AccountItem{}
					*firstDisk = it
				}
				diskSum += it.AmountMicros
			}
		}
	}
	if firstDisk == nil {
		t.Fatal("no disk item billed")
	}
	if firstDisk.QuantityMicros != 10*1000 {
		t.Fatalf("disk quantity per window = %d, want 10000 (10 gb-minutes)", firstDisk.QuantityMicros)
	}
	if diskSum != 600 {
		t.Fatalf("60 present windows of 10 GB at rate 1000 = %d micro-USD, want 600", diskSum)
	}
}

func TestR4OutOfOrderArrivalBillsPerWindowLikeTheSequentialRun(t *testing.T) {
	run := func(t *testing.T, order []int) []int64 {
		t.Helper()
		f := r4P4Fixture(t)
		p := int64(1800000000)
		r4P4Told(t, f, p)
		perWindow := []int64{}
		for _, i := range order {
			items := r4P1WindowReport(t, f.br, p-3600+60*int64(i))
			amount := int64(0)
			for _, it := range items {
				if it.SKU == "cpu" {
					amount += it.AmountMicros
				}
			}
			perWindow = append(perWindow, amount)
		}
		return perWindow
	}
	sequential := []int{}
	for i := 0; i < 60; i++ {
		sequential = append(sequential, i)
	}
	shuffled := make([]int, 0, 60)
	for i := 59; i >= 0; i-- {
		shuffled = append(shuffled, i)
	}
	even := []int{}
	odd := []int{}
	for i := 0; i < 60; i += 2 {
		even = append(even, i)
		odd = append(odd, i+1)
	}
	shuffled2 := append(append([]int{}, even...), odd...)
	seq := run(t, sequential)
	billed := int64(0)
	for _, amount := range seq {
		if amount > 0 {
			billed++
		}
	}
	if billed != 5 {
		t.Fatalf("sequential windows billed in full = %d, want 5", billed)
	}
	for name, order := range map[string][]int{"reversed": shuffled, "even-then-odd": shuffled2} {
		got := run(t, order)
		if len(got) != len(seq) {
			t.Fatalf("%s arrival produced %d window answers, want %d", name, len(got), len(seq))
		}
		for i := range seq {
			if (seq[i] > 0) != (got[i] > 0) {
				t.Fatalf("%s arrival billed window %d at %d micros; the sequential run billed it at %d micros: per-window amounts must match", name, i, got[i], seq[i])
			}
		}
	}
}

func r4P4Fixture(t *testing.T) *usageFixture {
	t.Helper()
	f := newUsageFixture(t)
	f.br.MaxItemAge = 21600
	if _, err := f.store.db.Exec(`UPDATE listings SET first_listed_at=? WHERE app_id='prov-1'`, 1799990000); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestR5FirstStopWindowAfterMissingWindowsIsBilled(t *testing.T) {
	f := r4P4Fixture(t)
	base := int64(1799996400)
	r5ReportWindow(t, f.br, base, "ord-1", "acc-1", 60, 2)
	r4P4StopFrom(t, f, f.br.Now().Unix())
	items := r5ReportWindow(t, f.br, base+360, "ord-1", "acc-1", 60, 2)
	if r5CpuWindows(items) != 1 {
		t.Fatalf("the first stop window after five missing windows was capped: %+v", items)
	}
}

func TestR5ZeroRunSecsStopWindowsDoNotCountTowardTheCap(t *testing.T) {
	f := r4P4Fixture(t)
	base := int64(1799996400)
	r4P4StopFrom(t, f, f.br.Now().Unix())
	for i := 0; i < 5; i++ {
		r5ReportWindow(t, f.br, base+60*int64(i), "ord-1", "acc-1", 0, 2)
	}
	billed := int64(0)
	for i := 5; i < 13; i++ {
		billed += r5CpuWindows(r5ReportWindow(t, f.br, base+60*int64(i), "ord-1", "acc-1", 60, 2))
	}
	if billed != 2+5 {
		t.Fatalf("run_secs 0 stop windows consumed the cap: %d of 7 windows billed", billed)
	}
}

func TestR5RefusedWindowsNeverResetTheStopCap(t *testing.T) {
	f := r4P4Fixture(t)
	base := int64(1799996400)
	r4P4StopFrom(t, f, f.br.Now().Unix())
	billed := int64(0)
	for i := 0; i < 6; i++ {
		billed += r5CpuWindows(r5ReportWindow(t, f.br, base+60*int64(i), "ord-1", "acc-1", 60, 2))
	}
	billed += r5CpuWindows(r5ReportWindow(t, f.br, base+360, "ord-not-mine", "acc-1", 60, 2))
	billed += r5CpuWindows(r5ReportWindow(t, f.br, base+420, "ord-1", "acc-1", 60, 4))
	billed += r5CpuWindows(r5ReportWindow(t, f.br, base+480, "ord-1", "acc-1", 60, 2))
	if billed != 6 {
		t.Fatalf("refused windows let a capped window be billed: %d billed, want 6", billed)
	}
}

func (s k3SnapStore) UsageSnapshot(ctx context.Context, providerAppID string, windowStart int64, orderIDs, sandboxIDs []string) (*snapshot, error) {
	if s.failSnapshot {
		return nil, errK3StoreDown
	}
	return s.Store.UsageSnapshot(ctx, providerAppID, windowStart, orderIDs, sandboxIDs)
}

func TestR5UsageSnapshotLoadsOnlyTheNamedOrdersTriples(t *testing.T) {
	f := newUsageFixture(t)
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-extra", "prov-1", "sbx-extra", "acc-9", "pr-9", "key-9")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-9", PrincipalID: "pr-9", KeyID: "key-9", Serve: true, RefreshedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	snap, err := f.store.UsageSnapshot(context.Background(), "prov-1", 1799999940, []string{"ord-1"}, []string{"sbx-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.triples) != 1 {
		t.Fatalf("the snapshot loaded %d triples; only the named orders' triple is allowed", len(snap.triples))
	}
	if _, ok := snap.triples[[3]string{"acc-1", "pr-1", "key-1"}]; !ok {
		t.Fatalf("the named order's own triple missing: %v", snap.triples)
	}
}

func TestClosingItemAtCloseTimeIsBilled(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-300)
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 300
		body["window_end"] = now - 240
		body["items"] = []map[string]any{windowItem(sbx, orderID, true)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "continue" {
		t.Fatalf("answer = %+v", answers[sbx])
	}
	if len(items) == 0 {
		t.Fatal("closing item at close time not billed")
	}
}

func TestClosingItemInFollowingWindowIsBilled(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-300)
	_, _, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 300
		body["window_end"] = now - 240
		body["items"] = []map[string]any{windowItem(sbx, orderID, false)}
	})
	if code != 200 || answers[sbx].Verdict != "continue" {
		t.Fatalf("first window: code %d answer %+v", code, answers[sbx])
	}
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 240
		body["window_end"] = now - 180
		body["items"] = []map[string]any{windowItem(sbx, orderID, true)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "continue" {
		t.Fatalf("closing answer = %+v", answers[sbx])
	}
	if len(items) == 0 {
		t.Fatal("closing item in the following window not billed")
	}
}

func TestNothingAfterAcceptedClosingItem(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-300)
	_, _, code, _ := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 300
		body["window_end"] = now - 240
		body["items"] = []map[string]any{windowItem(sbx, orderID, false)}
	})
	if code != 200 {
		t.Fatalf("first window code = %d", code)
	}
	_, _, code, _ = f.report(t, func(body map[string]any) {
		body["window_start"] = now - 240
		body["window_end"] = now - 180
		body["items"] = []map[string]any{windowItem(sbx, orderID, true)}
	})
	if code != 200 {
		t.Fatalf("closing window code = %d", code)
	}
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 180
		body["window_end"] = now - 120
		body["items"] = []map[string]any{windowItem(sbx, orderID, true)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "stop" || answers[sbx].Reason != "order_closed" {
		t.Fatalf("answer after closing item = %+v", answers[sbx])
	}
	if len(items) != 0 {
		t.Fatalf("window after accepted closing item billed: %+v", items)
	}
}

func TestWindowPast120SecondsAfterCloseIsRefused(t *testing.T) {
	now := int64(1800000000)
	f, sbx, orderID := closingWindowFixture(t, now-300)
	_, items, code, answers := f.report(t, func(body map[string]any) {
		body["window_start"] = now - 180
		body["window_end"] = now - 120
		body["items"] = []map[string]any{windowItem(sbx, orderID, false)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "continue" {
		t.Fatalf("window at exactly 120s: %+v", answers[sbx])
	}
	if len(items) == 0 {
		t.Fatal("window at exactly 120s not billed")
	}
	_, items, code, answers = f.report(t, func(body map[string]any) {
		body["window_start"] = now - 120
		body["window_end"] = now - 60
		body["items"] = []map[string]any{windowItem(sbx, orderID, false)}
	})
	if code != 200 {
		t.Fatalf("code = %d", code)
	}
	if answers[sbx].Verdict != "stop" || answers[sbx].Reason != "order_closed" {
		t.Fatalf("window starting 121s after close answer = %+v", answers[sbx])
	}
	if len(items) != 0 {
		t.Fatalf("window 121s after close billed: %+v", items)
	}
}

func TestR6SnapshotItemsFormWithUnknownFields(t *testing.T) {
	f := newUserFixture(t)
	r6SetSnaps(t, f.prov1, `{"items":[{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10,"extra":"x"}]}`)
	r6SetSnaps(t, f.prov2, `[]`)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("items form: code %d", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].CPU != 2 || orders[0].MemGB != 4 || orders[0].DiskGB != 10 {
		t.Fatalf("order = %+v", orders)
	}
}

func TestClosedItemClosesOrderInSameTransaction(t *testing.T) {
	f := newUsageFixture(t)
	inner := f.store
	failing := &failingForwardStore{SQLiteStore: inner, forwardErr: errors.New("forward failed")}
	f.br.Store = failing
	_, _, code, _ := f.report(t, nil)
	if code != http.StatusOK {
		t.Fatalf("code = %d", code)
	}
	ord, err := inner.GetOrder(context.Background(), "ord-2")
	if err != nil {
		t.Fatal(err)
	}
	if ord.State != OrderClosed {
		t.Fatalf("closed item left the order %s", ord.State)
	}
	f.br.Store = inner
	_, _, code2, answers2 := f.report(t, func(body map[string]any) {
		body["items"].([]map[string]any)[1]["run_secs"] = 30
	})
	if code2 != http.StatusOK || answers2["sbx-2"].Verdict != "continue" {
		t.Fatalf("repeat window answered from the stored one: %d %+v", code2, answers2["sbx-2"])
	}
}

func TestUsageSnapshotLoadsOnlyNamedOrders(t *testing.T) {
	f := newUsageFixture(t)
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-extra", "prov-1", "sbx-extra", "acc-9", "pr-9", "key-9")); err != nil {
		t.Fatal(err)
	}
	snap, err := f.store.UsageSnapshot(context.Background(), "prov-1", 1799999940, []string{"ord-1"}, []string{"sbx-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range snap.orders {
		if o.ID != "ord-1" {
			t.Fatalf("snapshot loaded order %s outside the report", o.ID)
		}
	}
	if len(snap.orders) != 1 {
		t.Fatalf("snapshot orders = %d", len(snap.orders))
	}
}

func TestR6UsageChecksUseAdvertisedSize(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 {
		t.Fatalf("orders = %+v", orders)
	}
	windowStart := f.br.Now().Unix()
	f.br.Now = func() time.Time { return time.Unix(windowStart+60, 0) }
	report := map[string]any{"window_start": windowStart, "window_end": windowStart + 60,
		"items": []map[string]any{{"sandbox_id": orders[0].SandboxID, "order_id": orders[0].ID,
			"account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 30, "present": true, "closed": false}}}
	raw, _ := json.Marshal(report)
	hcode, _, answers, billed, _ := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if hcode != http.StatusOK {
		t.Fatalf("usage: code %d", hcode)
	}
	if answers[orders[0].SandboxID].Verdict != "continue" {
		t.Fatalf("answer = %+v", answers[orders[0].SandboxID])
	}
	if len(billed) != 3 {
		t.Fatalf("billed items = %+v", billed)
	}
}
