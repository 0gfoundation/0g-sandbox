package acctbroker

import (
	"context"
	"fmt"
	"testing"
	"time"
)

type strangeOutcomes struct{ *w2UsageClient }

func (c strangeOutcomes) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	outcomes, verdicts, err := c.w2UsageClient.ReportUsage(ctx, items)
	for i := range outcomes {
		outcomes[i].Outcome = "parked"
	}
	return outcomes, verdicts, err
}

func leftOfPayer(t *testing.T, f *usageFixture) int64 {
	t.Helper()
	tv := storedVerdict(t, f, "acc-1")
	if len(tv.Scopes) != 1 || tv.Scopes[0].LeftMicros == nil {
		t.Fatalf("the stored answer names no remainder: %+v", tv)
	}
	return *tv.Scopes[0].LeftMicros
}

// What became of the charges and what the payer has left after them are one piece of news. Whoever stores the
// remainder first and ends there counts the same charges twice: they are off the remainder and they still wait.
func TestTheChargesAndTheRemainderAfterThemAreStoredTogether(t *testing.T) {
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	client := &w2UsageClient{}
	f.br.Accounts = client
	w2Left(t, f, 1<<40, wall)
	first := wall.Now().Unix() - 180
	_, items := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", first, 60)
	charge := w2Items(items)
	before := charge + charge/2
	client.leftAfter = before - charge
	w2Left(t, f, before, wall)

	if _, err := f.store.db.Exec(`CREATE TRIGGER nothing_is_settled BEFORE UPDATE OF sent_at ON account_outbox
		BEGIN SELECT RAISE(ABORT, 'the disk is full'); END`); err != nil {
		t.Fatal(err)
	}
	_ = f.br.DrainOutbox(context.Background(), 100)
	if sent, _, _ := w3Row(t, f, first); sent != 0 {
		t.Fatal("the charge was settled although nothing can be written")
	}
	if got := leftOfPayer(t, f); got != before {
		t.Fatalf("the charge still waits and the payer has %d left, want the %d from before it", got, before)
	}
	if ans, _ := w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", first+60, 0); ans.Verdict != "continue" {
		t.Fatalf("a charge counted twice stops a sandbox that is paid: %+v", ans)
	}

	if _, err := f.store.db.Exec(`DROP TRIGGER nothing_is_settled`); err != nil {
		t.Fatal(err)
	}
	client.leftAfter = before - charge
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if sent, _, _ := w3Row(t, f, first); sent == 0 {
		t.Fatal("the charge was not settled when it went out again")
	}
	if got := leftOfPayer(t, f); got != before-charge {
		t.Fatalf("after the charge the payer has %d left, want %d", got, before-charge)
	}
}

func TestAnAnswerThatSettlesNothingStillSaysWhatIsLeft(t *testing.T) {
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	client := &w2UsageClient{leftAfter: 777}
	f.br.Accounts = strangeOutcomes{client}
	w2Left(t, f, 1<<40, wall)
	first := wall.Now().Unix() - 180
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", first, 60)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if sent, _, _ := w3Row(t, f, first); sent != 0 {
		t.Fatal("a word nobody knows settled the charge")
	}
	if got := leftOfPayer(t, f); got != 777 {
		t.Fatalf("the payer has %d left, want the 777 of the answer", got)
	}
}

type answersPerKey struct {
	*w2UsageClient
	verdicts []Verdict
}

func (c answersPerKey) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	outcomes, _, err := c.w2UsageClient.ReportUsage(ctx, items)
	return outcomes, c.verdicts, err
}

func TestEachKeyOfACallKeepsItsOwnAnswer(t *testing.T) {
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-9", "prov-1", "sbx-9", "acc-1", "pr-1", "key-9")); err != nil {
		t.Fatal(err)
	}
	f.br.Accounts = answersPerKey{&w2UsageClient{}, []Verdict{
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true},
		{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-9", Reason: "key_budget"},
	}}
	first := wall.Now().Unix() - 180
	w2Report(t, f.br, "sbx-1", "ord-1", "acc-1", "pr-1", "key-1", first, 60)
	w2Report(t, f.br, "sbx-9", "ord-9", "acc-1", "pr-1", "key-9", first, 60)
	if err := f.br.DrainOutbox(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	stored, err := f.store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, tv := range stored {
		got[tv.KeyID] = fmt.Sprint(tv.Serve, " ", tv.Reason)
	}
	if got["key-1"] != "true " || got["key-9"] != "false key_budget" {
		t.Fatalf("one call named two keys, stored are %v", got)
	}
}
