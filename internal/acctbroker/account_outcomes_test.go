package acctbroker_test

import (
	"context"
	"testing"

	acctbroker "github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
)

func reportAndDrain(t *testing.T, br *acctbroker.Broker, windowStart int64, sbx string) map[string]bool {
	t.Helper()
	_, items := tbReportWindow(t, br, windowStart, sbx)
	eventIDs := map[string]bool{}
	for _, it := range items {
		eventIDs[it.EventID] = true
	}
	return eventIDs
}

func TestAppliedAndDuplicateSettleItems(t *testing.T) {
	for _, outcome := range []string{"applied", "duplicate"} {
		store, br, client, _ := newOutboxFixture(t, 0)
		eventIDs := reportAndDrain(t, br, 1800000000-60, "sbx-1")
		first := ""
		for id := range eventIDs {
			first = id
			break
		}
		client.ForceOutcome(first, outcome)
		if err := br.DrainOutbox(context.Background(), 10); err != nil {
			t.Fatalf("%s: drain: %v", outcome, err)
		}
		pending, err := store.PendingOutbox(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Fatalf("%s: entry not settled: %+v", outcome, pending)
		}
	}
}

func TestRejectedAndCollisionNeverResent(t *testing.T) {
	for _, outcome := range []string{"rejected", "event_id_collision"} {
		store, br, client, _ := newOutboxFixture(t, 0)
		eventIDs := reportAndDrain(t, br, 1800000000-60, "sbx-1")
		ids := []string{}
		for id := range eventIDs {
			ids = append(ids, id)
		}
		client.ForceOutcome(ids[0], outcome)
		if err := br.DrainOutbox(context.Background(), 10); err != nil {
			t.Fatalf("%s: drain: %v", outcome, err)
		}
		pending, err := store.PendingOutbox(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) != 0 {
			t.Fatalf("%s: poisoned entry still pending: %+v", outcome, pending)
		}
		_, _, reports := client.Counters()
		if reports != 1 {
			t.Fatalf("%s: unexpected report calls %d", outcome, reports)
		}
		if err := br.DrainOutbox(context.Background(), 10); err != nil {
			t.Fatal(err)
		}
		_, _, reports2 := client.Counters()
		if reports2 != reports {
			t.Fatalf("%s: item re-sent after %s", outcome, outcome)
		}
		applied := client.AppliedEventIDs()
		if applied[ids[0]] && outcome == "rejected" {
			t.Fatalf("%s: item applied", outcome)
		}
	}
}

func TestFeedKindsRereadVerdictAndKey(t *testing.T) {
	store, br, client, _ := newOutboxFixture(t, 0)
	payer := acctbroker.TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "0xabc", Serve: true, RefreshedAt: 1800000000}
	if _, err := store.StartOrder(context.Background(), "ord-sbx-1", payer, acctbroker.KeyState{}, "0xabc", false, 0, payer.RefreshedAt); err != nil {
		t.Fatal(err)
	}
	lookupBefore, _, _ := client.Counters()
	client.PushEvent(accountfake.FeedEvent{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "0xabc", Type: "verdict", Reason: "over_budget"})
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	lookupMid, _, _ := client.Counters()
	if lookupMid <= lookupBefore {
		t.Fatal("verdict event did not re-read the payer")
	}
	client.PushEvent(accountfake.FeedEvent{AccountID: "acc-1", KeyID: "0xabc", Type: "key", Reason: "rotated"})
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	lookupAfter, _, _ := client.Counters()
	if lookupAfter <= lookupMid {
		t.Fatal("key event did not re-read the payer")
	}
}

func TestSuspensionAndAccountFeedStopAndResume(t *testing.T) {
	store, br, client, _ := newOutboxFixture(t, 0)
	client.SetStopped("acc-1", true, "non_payment")
	client.PushEvent(accountfake.FeedEvent{AccountID: "acc-1", Type: "suspension", Reason: "non_payment"})
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	answers, _ := tbReportWindow(t, br, 1800000000-60, "sbx-1")
	if answers["sbx-1"].Verdict != "stop" || answers["sbx-1"].Reason != "non_payment" {
		t.Fatalf("after suspension: %+v", answers["sbx-1"])
	}
	client.SetStopped("acc-1", false, "")
	client.PushEvent(accountfake.FeedEvent{AccountID: "acc-1", Type: "account", Reason: "resumed"})
	if err := br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	tv, ok := tripleOf(t, store, "acc-1", "pr-1", "key-1")
	if !ok || !tv.Serve {
		t.Fatalf("after resume: %+v", tv)
	}
}
