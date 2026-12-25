package acctbroker

import (
	"context"
	"testing"
	"time"
)

func waitTwoMinutes(t *testing.T, f *usageFixture) int64 {
	t.Helper()
	now := f.br.Now().Unix()
	waiting := m2Total(m2Report(t, f.br, now-240, 60)) + m2Total(m2Report(t, f.br, now-180, 60))
	if waiting == 0 {
		t.Fatal("nothing waits")
	}
	return waiting
}

func setScopes(t *testing.T, f *usageFixture, scopes ...Scope) {
	t.Helper()
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
		Scopes: scopes, RefreshedAt: f.br.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
}

func TestChargesThatComeToExactlyTheRestStopTheSandbox(t *testing.T) {
	f := newUsageFixture(t)
	waiting := waitTwoMinutes(t, f)
	now := f.br.Now().Unix()
	setScopes(t, f, Scope{Kind: "payer", ID: "acc-1", LeftMicros: ptrOf(waiting + 1)})
	ans, items := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", now-120, 60)
	if ans.Verdict != "continue" {
		t.Fatalf("a micro is left: %+v", ans)
	}
	setScopes(t, f, Scope{Kind: "payer", ID: "acc-1", LeftMicros: ptrOf(waiting + w2Items(items))})
	if ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", now-60, 60); ans.Verdict != "stop" || ans.Reason != "no_funds" {
		t.Fatalf("nothing is left: %+v", ans)
	}
}

func TestWhatWaitsCountsAgainstACard(t *testing.T) {
	f := newUsageFixture(t)
	waiting := waitTwoMinutes(t, f)
	setScopes(t, f, Scope{Kind: "payer", ID: "acc-boss", LeftMicros: ptrOf(waiting * 1000)},
		Scope{Kind: "sponsorship", ID: "card-7", LeftMicros: ptrOf(waiting)})
	ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", f.br.Now().Unix()-60, 60)
	if ans.Verdict != "stop" || ans.Reason != "sponsor_cap" {
		t.Fatalf("the card's amount is used up by what waits: %+v", ans)
	}
}

func TestACreateIsMeasuredAgainstWhatIsLeftAfterTheWaitingCharges(t *testing.T) {
	f := newUsageFixture(t)
	waiting := waitTwoMinutes(t, f)
	const cost = 5000
	for _, tc := range []struct {
		name  string
		left  int64
		short bool
		told  int64
	}{
		{"enough for both", waiting + cost, false, 0},
		{"one micro short", waiting + cost - 1, true, cost - 1},
		{"less than what waits", waiting - 1, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verdict := Verdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true,
				Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: ptrOf(tc.left)}}}
			cover := f.br.scopeCover(context.Background(), "acc-1", "ord-1", verdict, cost, true)
			if cover.Err != nil || cover.Short != tc.short || cover.Left != tc.told {
				t.Fatalf("with %d left and %d waiting: %+v, want short=%v and %d left", tc.left, waiting, cover, tc.short, tc.told)
			}
		})
	}
}

func TestOnlyTheRestOfAMinuteGoesOnWaiting(t *testing.T) {
	f, client, _ := newWaitingFixture(t)
	clock := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = clock.Now
	f.br.MaxItemAge = 7 * 86400
	ws := clock.Now().Unix() - 120
	items := m2ItemsBySKU(m2Report(t, f.br, ws, 60))
	disk := items["disk"]
	client.ForceRefusal(disk.EventID, "unknown_sku")
	drain := func() {
		t.Helper()
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	drain()
	waiting, err := f.store.WaitingChargesByTriple(context.Background())
	if err != nil || len(waiting) != 1 || waiting[0].Micros != disk.AmountMicros {
		t.Fatalf("%+v %v wait, want the disk's %d alone", waiting, err, disk.AmountMicros)
	}
	for minute := 1; minute < 10; minute++ {
		clock.advance(time.Minute)
		m2Report(t, f.br, clock.Now().Unix()-60, 60)
		drain()
	}
	if n := w3SentCount(client, disk.EventID); n != 1 {
		t.Fatalf("the item that waits went out %d times beside the later minutes, want once in ten minutes", n)
	}
	clock.advance(time.Minute)
	drain()
	if n := w3SentCount(client, disk.EventID); n != 2 {
		t.Fatalf("after ten minutes the item went out %d times, want twice", n)
	}
	if n := w3SentCount(client, items["cpu"].EventID); n != 1 {
		t.Fatalf("the settled item went out %d times, want once", n)
	}
}

type strangeWordClient struct {
	*m2Accounts
	strange string
}

func (c *strangeWordClient) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	outcomes, verdicts, err := c.m2Accounts.ReportUsage(ctx, items)
	for i := range outcomes {
		if outcomes[i].EventID == c.strange {
			outcomes[i].Outcome = "deferred"
		}
	}
	return outcomes, verdicts, err
}

func TestAWordNobodyKnowsHoldsUpItsOwnItemAlone(t *testing.T) {
	f, client, _ := newWaitingFixture(t)
	ws := f.br.Now().Unix() - 120
	items := m2ItemsBySKU(m2Report(t, f.br, ws, 60))
	f.br.Accounts = &strangeWordClient{m2Accounts: client, strange: items["disk"].EventID}
	for range 3 {
		if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
	}
	if sent, never, kept := w3Row(t, f, ws); sent != 0 || never != 0 || len(kept) != 1 || kept[0].SKU != "disk" {
		t.Fatalf("sent=%d never=%d, the row keeps %+v, want the disk alone", sent, never, kept)
	}
	if n := w3SentCount(client, items["cpu"].EventID); n != 1 {
		t.Fatalf("the settled item went out %d times, want once", n)
	}
}
