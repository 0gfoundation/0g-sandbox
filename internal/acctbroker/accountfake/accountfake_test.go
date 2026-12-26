package accountfake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

func item(eventID string, qty, rate, amount int64, windowStart int64) acctbroker.UsageItemReport {
	return acctbroker.UsageItemReport{EventID: eventID, AccountID: "acc-1", SKU: "cpu",
		WindowStart: windowStart, WindowEnd: windowStart + 60, QuantityMicros: qty, RateMicros: rate, AmountMicros: amount}
}

func TestClientBehavesLikeAccount(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{
		Keys: map[string]KeyEntry{
			"0xabc": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}},
		},
		Balances: map[string]int64{"acc-1": 5000},
	}, func() int64 { return now })
	ctx := context.Background()
	key, err := c.LookupKey(ctx, "0xabc")
	if err != nil || key.AccountID != "acc-1" || key.KeyID != "0xabc" || len(key.Products) != 1 {
		t.Fatalf("key = %+v %v", key, err)
	}
	if _, err := c.LookupKey(ctx, "0xdef"); err == nil {
		t.Fatal("unknown key accepted")
	}
	outcomes, verdicts, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-1", 1000, 100000, 100, now-60)})
	if err != nil || len(outcomes) != 1 || outcomes[0].Outcome != "applied" {
		t.Fatalf("applied = %v %v", outcomes, err)
	}
	if len(verdicts) != 1 || !verdicts[0].Serve {
		t.Fatalf("verdicts = %+v", verdicts)
	}
	if bal := c.Balance("acc-1"); bal != 4900 {
		t.Fatalf("balance = %d", bal)
	}
	outcomes, _, err = c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-1", 1000, 100000, 100, now-60)})
	if err != nil || outcomes[0].Outcome != "duplicate" {
		t.Fatalf("repeat = %v %v", outcomes, err)
	}
	if bal := c.Balance("acc-1"); bal != 4900 {
		t.Fatalf("double-send reduced twice: %d", bal)
	}
	c.SetStopped("acc-1", true, "non_payment")
	v, _ := c.Verdict(ctx, "acc-1", "pr-1", "0xabc")
	if v.Serve || v.Reason != "non_payment" {
		t.Fatalf("verdict after stop = %+v", v)
	}
	c.SetStopped("acc-1", false, "")
	if v2, _ := c.Verdict(ctx, "acc-1", "pr-1", "0xabc"); !v2.Serve {
		t.Fatal("resume failed")
	}
	c.SetReclaim("acc-1", true)
	if ok, _ := c.ReclaimCheck(ctx, "acc-1"); !ok {
		t.Fatal("reclaim false")
	}
	if ids := c.AppliedEventIDs(); !ids["ev-1"] || len(ids) != 1 {
		t.Fatalf("applied = %v", ids)
	}
}

func TestClientChecksArithmetic(t *testing.T) {
	c := NewFrom(File{Balances: map[string]int64{"acc-1": 1_000_000}})
	ctx := context.Background()
	cases := []struct {
		eventID           string
		qty, rate, amount int64
		want              string
	}{
		{"ev-ok", 1000, 100000, 100, "applied"},
		{"ev-ok-half", 1500, 1000, 2, "applied"},
		{"ev-ok-off-by-one", 1000, 100000, 101, "applied"},
		{"ev-bad", 1000, 100000, 900, "rejected"},
		{"ev-bad-half", 1500, 1000, 0, "rejected"},
	}
	for _, tc := range cases {
		outcomes, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item(tc.eventID, tc.qty, tc.rate, tc.amount, 0)})
		if err != nil {
			t.Fatal(err)
		}
		if outcomes[0].Outcome != tc.want {
			t.Fatalf("%s: outcome = %s, want %s", tc.eventID, outcomes[0].Outcome, tc.want)
		}
	}
}

func TestClientRefusesOldAndLargeItems(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{Balances: map[string]int64{"acc-1": 1_000_000_000}, MaxItemAgeSecs: 3600, MaxItemMicros: 1000},
		func() int64 { return now })
	ctx := context.Background()
	outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-old", 1000, 100000, 100, now-7200)})
	if outcomes[0].Outcome != "rejected" || outcomes[0].Reason != "too_old" {
		t.Fatalf("old item = %+v", outcomes[0])
	}
	outcomes, _, _ = c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-big", 100000, 100000, 10000, now-60)})
	if outcomes[0].Outcome != "rejected" || outcomes[0].Reason != "over_item_max" {
		t.Fatalf("large item = %+v", outcomes[0])
	}
	outcomes, _, _ = c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-fresh", 1000, 100000, 100, now-60)})
	if outcomes[0].Outcome != "applied" {
		t.Fatalf("fresh item = %+v", outcomes[0])
	}
}

func TestClientReturnsEachOutcome(t *testing.T) {
	c := NewFrom(File{Balances: map[string]int64{"acc-1": 1_000_000}})
	ctx := context.Background()
	for _, outcome := range []string{"applied", "duplicate", "held", "rejected", "event_id_collision"} {
		eventID := "ev-" + outcome
		c.ForceOutcome(eventID, outcome)
		got, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item(eventID, 1000, 100000, 100, 0)})
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Outcome != outcome {
			t.Fatalf("forced %s = %s", outcome, got[0].Outcome)
		}
	}
}

func TestClientSuspendedAndExpiredKeys(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{Keys: map[string]KeyEntry{
		"0xsusp": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}, Suspended: true},
		"0xexp":  {AccountID: "acc-2", PrincipalID: "pr-2", Products: []string{"sandbox"}, ExpiresAt: now - 1},
		"0xfine": {AccountID: "acc-3", PrincipalID: "pr-3", Products: []string{"sandbox"}, ExpiresAt: now + 3600},
	}, Balances: map[string]int64{"acc-1": 1000, "acc-2": 1000, "acc-3": 1}}, func() int64 { return now })
	ctx := context.Background()
	k, err := c.LookupKey(ctx, "0xsusp")
	if err != nil || !k.Suspended {
		t.Fatalf("suspended key = %+v %v", k, err)
	}
	if v, _ := c.Verdict(ctx, "acc-1", "pr-1", "0xsusp"); !v.Serve {
		t.Fatalf("a suspended key keeps a serving verdict: %+v", v)
	}
	if v, _ := c.Verdict(ctx, "acc-2", "pr-2", "0xexp"); !v.Serve {
		t.Fatalf("an expired key keeps a serving verdict: %+v", v)
	}
	if v, _ := c.Verdict(ctx, "acc-3", "pr-3", "0xfine"); !v.Serve {
		t.Fatalf("valid verdict = %+v", v)
	}
}

func TestClientEmitsFourFeedKinds(t *testing.T) {
	c := NewFrom(File{})
	c.PushEvent(FeedEvent{AccountID: "acc-1", Type: "suspension", Reason: "non_payment"})
	c.PushEvent(FeedEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "0xk", Type: "verdict", Reason: "over_budget"})
	c.PushEvent(FeedEvent{AccountID: "acc-1", KeyID: "0xk", Type: "key", Reason: "rotated"})
	c.PushEvent(FeedEvent{AccountID: "acc-2", Type: "account", Reason: "resumed"})
	ctx := context.Background()
	events, cursor, err := c.Feed(ctx, "")
	if err != nil || len(events) != 4 || cursor != "4" {
		t.Fatalf("feed = %v %s %v", events, cursor, err)
	}
	kinds := map[string]bool{}
	for _, ev := range events {
		kinds[ev.Type] = true
	}
	for _, kind := range []string{"verdict", "suspension", "key", "account"} {
		if !kinds[kind] {
			t.Fatalf("kind %s missing: %+v", kind, events)
		}
	}
	more, next, err := c.Feed(ctx, cursor)
	if err != nil || len(more) != 0 {
		t.Fatalf("second feed = %v %s %v", more, next, err)
	}
}

func TestLoadFromFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")
	raw, _ := json.Marshal(File{
		Keys:        map[string]KeyEntry{"0xabc": {AccountID: "acc-1", Products: []string{"sandbox"}}},
		Balances:    map[string]int64{"acc-1": 5000},
		FailReports: 1,
	})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadAt(path, func() int64 { return time.Now().Unix() })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-1", 1000, 100000, 100, 0)}); err == nil {
		t.Fatal("injected failure missing")
	}
	if bal := c.Balance("acc-1"); bal != 5000 {
		t.Fatalf("balance after failed report = %d", bal)
	}
	if _, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{item("ev-1", 1000, 100000, 100, 0)}); err != nil {
		t.Fatal(err)
	}
	if bal := c.Balance("acc-1"); bal != 4900 {
		t.Fatalf("balance = %d", bal)
	}
}

func strictItem(eventID, account, sku string, windowStart, windowEnd, qty, rate, amount int64) acctbroker.UsageItemReport {
	return acctbroker.UsageItemReport{EventID: eventID, AccountID: account, PrincipalID: "pr-1", KeyID: "0xk",
		SKU: sku, WindowStart: windowStart, WindowEnd: windowEnd, QuantityMicros: qty, RateMicros: rate, AmountMicros: amount}
}

func TestReportUsageRefusesAnUnknownAccount(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{
		Keys:     map[string]KeyEntry{"0xk": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}}},
		Balances: map[string]int64{"acc-2": 1000},
	}, func() int64 { return now })
	ctx := context.Background()
	outcomes, verdicts, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{
		strictItem("ev-ghost", "acc-9", "cpu", now-60, now, 1000, 100000, 100)})
	if err != nil {
		t.Fatal(err)
	}
	if outcomes[0].Outcome != "rejected" || outcomes[0].Reason != "unknown_account" {
		t.Fatalf("an account nobody knows: %+v", outcomes[0])
	}
	if len(verdicts) != 0 {
		t.Fatalf("a verdict for an account nobody knows: %+v", verdicts)
	}
	outcomes, _, err = c.ReportUsage(ctx, []acctbroker.UsageItemReport{
		strictItem("ev-known", "acc-2", "cpu", now-60, now, 1000, 100000, 100)})
	if err != nil || outcomes[0].Outcome != "applied" {
		t.Fatalf("a balance alone names the account: %+v %v", outcomes[0], err)
	}
}

func TestReportUsageRefusesNamesThatAreNoSKU(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{Balances: map[string]int64{"acc-1": 1000000}}, func() int64 { return now })
	ctx := context.Background()
	bad := []string{"CPU", "9cpu", "cpu-min", "c_p-u", ""}
	bad = append(bad, "c"+strings.Repeat("c", 64))
	for _, sku := range bad {
		outcomes, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{
			strictItem("ev-"+sku, "acc-1", sku, now-60, now, 1000, 100000, 100)})
		if err != nil {
			t.Fatal(err)
		}
		if outcomes[0].Outcome != "rejected" || outcomes[0].Reason != "unknown_sku" {
			t.Fatalf("%q: %+v", sku, outcomes[0])
		}
	}
}

func TestReportUsageTakesTheFileSKUList(t *testing.T) {
	now := int64(1800000000)
	raw := `{"balances":{"acc-1":1000000},"skus":["cpu","mem"]}`
	var f File
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatal(err)
	}
	c := NewFromAt(f, func() int64 { return now })
	ctx := context.Background()
	outcomes, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{
		strictItem("ev-listed", "acc-1", "mem", now-60, now, 1000, 100000, 100)})
	if err != nil || outcomes[0].Outcome != "applied" {
		t.Fatalf("a name in the list: %+v %v", outcomes[0], err)
	}
	outcomes, _, _ = c.ReportUsage(ctx, []acctbroker.UsageItemReport{
		strictItem("ev-off-list", "acc-1", "disk", now-60, now, 1000, 100000, 100)})
	if outcomes[0].Outcome != "rejected" || outcomes[0].Reason != "unknown_sku" {
		t.Fatalf("a name another one kept: %+v", outcomes[0])
	}
}

func TestReportUsageNamesTheRefusalReasonsAsTheServiceDoes(t *testing.T) {
	now := int64(1800000000)
	dayStart := now - now%86400
	c := NewFromAt(File{Balances: map[string]int64{"acc-1": 1_000_000_000}, MaxItemMicros: 1000},
		func() int64 { return now })
	ctx := context.Background()
	good := acctbroker.UsageItemReport{EventID: "ev-max-ok", AccountID: "acc-1", SKU: "cpu",
		WindowStart: dayStart + 3600, WindowEnd: dayStart + 3660, QuantityMicros: 1000, RateMicros: 100000, AmountMicros: 100}
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{good}); outcomes[0].Outcome != "applied" {
		t.Fatalf("at the limit: %+v", outcomes[0])
	}
	over := good
	over.EventID, over.QuantityMicros, over.AmountMicros = "ev-max", 10010, 1001
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{over}); outcomes[0].Outcome != "rejected" ||
		outcomes[0].Reason != "over_item_max" {
		t.Fatalf("above the limit: %+v", outcomes[0])
	}
	future := good
	future.EventID, future.WindowStart, future.WindowEnd = "ev-future", now+1, now+61
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{future}); outcomes[0].Outcome != "rejected" ||
		outcomes[0].Reason != "in_future" {
		t.Fatalf("a window that ends later: %+v", outcomes[0])
	}
	crossing := good
	crossing.EventID = "ev-cross"
	crossing.WindowStart, crossing.WindowEnd = dayStart-30, dayStart+30
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{crossing}); outcomes[0].Outcome != "rejected" ||
		outcomes[0].Reason != "crosses_day" {
		t.Fatalf("a window that spans two days: %+v", outcomes[0])
	}
	longID := good
	longID.EventID = "e" + strings.Repeat("v", 153)
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{longID}); outcomes[0].Outcome != "applied" {
		t.Fatalf("154 bytes of event id: %+v", outcomes[0])
	}
	longID.EventID = "e" + strings.Repeat("v", 154) + "x"
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{longID}); outcomes[0].Outcome != "rejected" ||
		outcomes[0].Reason != "event_id_too_long" {
		t.Fatalf("more than 154 bytes of event id: %+v", outcomes[0])
	}
}

func TestReportUsageTellsTheCollisionFromTheRepeat(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{Balances: map[string]int64{"acc-1": 100000}}, func() int64 { return now })
	ctx := context.Background()
	first := strictItem("ev-A", "acc-1", "cpu", now-60, now, 1000, 100000, 100)
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{first}); outcomes[0].Outcome != "applied" {
		t.Fatalf("the first: %+v", outcomes[0])
	}
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{first}); outcomes[0].Outcome != "duplicate" ||
		outcomes[0].Reason != "seen" {
		t.Fatalf("the same numbers again: %+v", outcomes[0])
	}
	if bal := c.Balance("acc-1"); bal != 99900 {
		t.Fatalf("the repeat was charged: %d", bal)
	}
	again := acctbroker.UsageItemReport(first)
	again.EventID, again.QuantityMicros, again.AmountMicros = "EV-a", 2000, 200
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{again}); outcomes[0].Outcome != "event_id_collision" {
		t.Fatalf("other numbers under the same id, whatever the case: %+v", outcomes[0])
	}
	sameNums := acctbroker.UsageItemReport(first)
	sameNums.EventID = "EV-A"
	if outcomes, _, _ := c.ReportUsage(ctx, []acctbroker.UsageItemReport{sameNums}); outcomes[0].Outcome != "duplicate" {
		t.Fatalf("the same id whatever the case, the same numbers: %+v", outcomes[0])
	}
}

func TestReportUsageRefusesAThousandAndOneItems(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{Balances: map[string]int64{"acc-1": 1_000_000_000}}, func() int64 { return now })
	items := make([]acctbroker.UsageItemReport, 1001)
	for i := range items {
		items[i] = strictItem(fmt.Sprintf("ev-%d", i), "acc-1", "cpu", now-60, now, 1000, 100000, 100)
	}
	if _, _, err := c.ReportUsage(context.Background(), items); !errors.Is(err, acctbroker.ErrRefused) {
		t.Fatalf("a thousand and one items: %v", err)
	}
}

func TestReportUsageAnswersVerdictsForSettledPayersOnly(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{Balances: map[string]int64{"acc-1": 100000, "acc-2": 100000}}, func() int64 { return now })
	ctx := context.Background()
	_, verdicts, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{
		strictItem("ev-one", "acc-1", "cpu", now-60, now, 1000, 100000, 100),
		strictItem("ev-two", "acc-1", "cpu", now-60, now, 1000, 100000, 100),
		strictItem("ev-bad", "acc-2", "cpu", now-60, now, 1, 100000, 9999),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(verdicts) != 1 || verdicts[0].AccountID != "acc-1" {
		t.Fatalf("verdicts = %+v", verdicts)
	}
}

func TestVerdictOfAnUnknownAccountIsAnError(t *testing.T) {
	c := NewFrom(File{Balances: map[string]int64{"acc-1": 1000}})
	ctx := context.Background()
	if _, err := c.Verdict(ctx, "acc-9", "pr-9", "0xk"); err == nil || !strings.Contains(err.Error(), "unknown account") {
		t.Fatalf("Verdict of a stranger: %v", err)
	}
	answers, err := c.Verdicts(ctx, []acctbroker.VerdictEntry{
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "0xk"},
		{AccountID: "acc-9", PrincipalID: "pr-9", KeyID: "0xk"},
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "0xk"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if answers[1].Err == nil || !strings.Contains(answers[1].Err.Error(), "unknown account") {
		t.Fatalf("Verdicts of a stranger: %+v", answers[1])
	}
	if answers[0].Err != nil || !answers[0].Verdict.Serve || answers[2].Err != nil {
		t.Fatalf("the others are left alone: %+v", answers)
	}
}

func TestARevokedOrExpiredKeyStillHasAServingVerdict(t *testing.T) {
	now := int64(1800000000)
	c := NewFromAt(File{
		Keys: map[string]KeyEntry{
			"0xsusp": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}, Suspended: true},
			"0xstop": {AccountID: "acc-2", PrincipalID: "pr-2", Products: []string{"sandbox"}},
		},
		Balances: map[string]int64{"acc-1": 1000, "acc-2": 1000},
	}, func() int64 { return now })
	ctx := context.Background()
	if v, _ := c.Verdict(ctx, "acc-1", "pr-1", "0xsusp"); !v.Serve {
		t.Fatalf("a suspended key keeps its verdict: %+v", v)
	}
	c.SetStopKey("0xstop", "key_revoked")
	if v, _ := c.Verdict(ctx, "acc-2", "pr-2", "0xstop"); !v.Serve {
		t.Fatalf("a stopped key keeps its verdict: %+v", v)
	}
	key, err := c.LookupKey(ctx, "0xstop")
	if err != nil {
		t.Fatal(err)
	}
	if !key.Suspended {
		t.Fatalf("the lookup tells about the key: %+v", key)
	}
	if v, err := c.Verdict(ctx, "acc-2", "pr-2", "0xnobody"); err != nil {
		t.Fatalf("the verdict says nothing about keys: %v", err)
	} else if !v.Serve {
		t.Fatalf("an unknown key keeps the verdict: %+v", v)
	}
}

func TestAnswersCarryTheHeadOfTheFeedAsTheirCursor(t *testing.T) {
	now := int64(1_700_000_000)
	c := NewFromAt(File{Keys: map[string]KeyEntry{
		"0xk": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}},
	}, Balances: map[string]int64{"acc-1": 100000}}, func() int64 { return now })
	c.PushEvent(FeedEvent{AccountID: "acc-1", Type: "account", Reason: "resumed"})
	ctx := context.Background()
	key, err := c.LookupKey(ctx, "0xk")
	if err != nil {
		t.Fatal(err)
	}
	if key.Cursor != 1 {
		t.Fatalf("LookupKey cursor = %d", key.Cursor)
	}
	if key.Verdict == nil || key.Verdict.Cursor != 1 {
		t.Fatalf("the verdict the lookup carries: %+v", key.Verdict)
	}
	answers, err := c.Verdicts(ctx, []acctbroker.VerdictEntry{{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "0xk"}})
	if err != nil {
		t.Fatal(err)
	}
	if answers[0].Verdict.Cursor != 1 {
		t.Fatalf("Verdicts cursor = %+v", answers[0].Verdict)
	}
	_, verdicts, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{
		strictItem("ev-c", "acc-1", "cpu", now-60, now, 1000, 100000, 100)})
	if err != nil {
		t.Fatal(err)
	}
	if len(verdicts) != 1 || verdicts[0].Cursor != 1 {
		t.Fatalf("ReportUsage cursor: %+v", verdicts)
	}
}

func keepLastEvents(t *testing.T, c *Client, n int) {
	t.Helper()
	keeper, ok := any(c).(interface{ KeepLastEvents(int) })
	if !ok {
		t.Fatal("KeepLastEvents is missing")
	}
	keeper.KeepLastEvents(n)
}

func setFeedWait(t *testing.T, c *Client, d time.Duration) {
	t.Helper()
	waiter, ok := any(c).(interface{ SetFeedWait(time.Duration) })
	if !ok {
		t.Fatal("SetFeedWait is missing")
	}
	waiter.SetFeedWait(d)
}

func TestFeedCursorsGrowAndNeverStartAgain(t *testing.T) {
	c := NewFrom(File{})
	for i := 0; i < 3; i++ {
		c.PushEvent(FeedEvent{AccountID: "acc-1", Type: "account", Reason: "resumed"})
	}
	ctx := context.Background()
	events, cursor, err := c.Feed(ctx, "")
	if err != nil || len(events) != 3 {
		t.Fatalf("the first answer: %v %s %v", events, cursor, err)
	}
	if cursor != "3" {
		t.Fatalf("cursor = %s, want the last number handed out", cursor)
	}
	more, next, err := c.Feed(ctx, cursor)
	if err != nil || len(more) != 0 || next != "3" {
		t.Fatalf("nothing new: %v %s %v", more, next, err)
	}
	keepLastEvents(t, c, 1)
	_, again, err := c.Feed(ctx, "")
	if !errors.Is(err, acctbroker.ErrFeedGone) || again != "3" {
		t.Fatalf("from the start the dropped events are missed: %s %v", again, err)
	}
	c.PushEvent(FeedEvent{AccountID: "acc-1", Type: "account", Reason: "again"})
	events, further, err := c.Feed(ctx, again)
	if err != nil || len(events) != 1 || further != "4" {
		t.Fatalf("the next event has a number no old one had: %v %s %v", events, further, err)
	}
}

func TestAnAnswerWithoutEventsCanCarryAFurtherCursor(t *testing.T) {
	c := NewFrom(File{})
	_, cursor, err := c.Feed(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if cursor != "0" {
		t.Fatalf("the empty feed's cursor = %q", cursor)
	}
}

func TestFeedRefusesACursorItCanNoLongerServe(t *testing.T) {
	c := NewFrom(File{})
	for i := 0; i < 4; i++ {
		c.PushEvent(FeedEvent{AccountID: "acc-1", Type: "key", KeyID: "0xk"})
	}
	ctx := context.Background()
	if _, _, err := c.Feed(ctx, "5"); !errors.Is(err, acctbroker.ErrFeedGone) {
		t.Fatalf("a cursor past the head: %v", err)
	}
	keepLastEvents(t, c, 2)
	events, next, err := c.Feed(ctx, "1")
	if !errors.Is(err, acctbroker.ErrFeedGone) {
		t.Fatalf("a cursor older than the oldest kept event: %v", err)
	}
	if len(events) != 0 || next != "4" {
		t.Fatalf("the head is the way on: %v %s", events, next)
	}
	if _, next, err := c.Feed(ctx, "3"); err != nil || next != "4" {
		t.Fatalf("a cursor the kept events still cover: %s %v", next, err)
	}
}

func TestFeedWaitsForAnEventUpToTheTimeTheTestGives(t *testing.T) {
	c := NewFrom(File{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, cursor, err := c.Feed(ctx, "")
	if err != nil || cursor != "0" {
		t.Fatalf("before any event: %s %v", cursor, err)
	}
	quick, _, err := c.Feed(ctx, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if quick != nil {
		t.Fatalf("without the wait the answer is at once: %v", quick)
	}
	setFeedWait(t, c, 50*time.Millisecond)
	began := time.Now()
	go func() {
		time.Sleep(20 * time.Millisecond)
		c.PushEvent(FeedEvent{AccountID: "acc-1", Type: "key", KeyID: "0xk"})
	}()
	events, further, err := c.Feed(ctx, cursor)
	if err != nil || len(events) != 1 || further != "1" {
		t.Fatalf("the waited-for event: %v %s %v", events, further, err)
	}
	if waited := time.Since(began); waited < 15*time.Millisecond {
		t.Fatalf("the answer came at once: %v", waited)
	}
	setFeedWait(t, c, 30*time.Millisecond)
	began = time.Now()
	empty, _, err := c.Feed(ctx, further)
	if err != nil || len(empty) != 0 {
		t.Fatalf("the wait ends: %v %v", empty, err)
	}
	if waited := time.Since(began); waited < 25*time.Millisecond {
		t.Fatalf("the answer did not wait: %v", waited)
	}
}
