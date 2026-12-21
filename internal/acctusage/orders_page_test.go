package acctusage

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestMissingAlertNamesOrderSandboxAndDuration(t *testing.T) {
	f := newFixture(t)
	alerter := &detailAlerter{}
	f.sampler = samplerWithAlerter(t, f, alerter,
		stateGetter{err: errMissingLookup})
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor}, [][]daytona.Sandbox{{acct("sb", "started")}})
	runTicks(t, f, []int64{anchor + 15}, [][]daytona.Sandbox{{}})
	runTicks(t, f, []int64{anchor + 1230}, [][]daytona.Sandbox{{}})

	ev := alerter.first(alert.Kind("acctusage_missing_unconfirmed"))
	if ev == nil {
		t.Fatal("twenty minutes missing and unconfirmed must alert")
	}
	if !strings.Contains(ev.title, "o-sb") || !strings.Contains(ev.title, "sb") {
		t.Fatalf("the missing alert must name the order and the sandbox, got %q", ev.title)
	}
	if !strings.Contains(ev.title, "20m15s") {
		t.Fatalf("the missing alert must say how long it has been missing, got %q", ev.title)
	}
	if strings.Contains(ev.title, "ten minutes") {
		t.Fatalf("the missing alert must not claim a fixed ten minutes, got %q", ev.title)
	}
	if ev.fields["order"] != "o-sb" || ev.fields["missing_secs"].(int64) != 1215 {
		t.Fatalf("the missing alert must carry the order and the missing seconds, got %+v", ev.fields)
	}
}

func TestOrdersPageNewestFirstWithTruncated(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, stateGetter{})
	for i := 0; i < 501; i++ {
		rec := seeded("sb-03d")
		rec.SandboxID = itoa3(i)
		rec.OrderID = "o-" + itoa3(i)
		rec.CreatedAt = int64(i + 1)
		if err := f.ledger.Create(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	views, truncated, err := f.sampler.OrdersPaged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if truncated != true {
		t.Fatalf("more than five hundred orders must report truncated, got %v", truncated)
	}
	if len(views) != 500 {
		t.Fatalf("the list must cap at five hundred, got %d", len(views))
	}
	if views[0].OrderID != "o-500" {
		t.Fatalf("the list must be newest first, got %q first of %d", views[0].OrderID, len(views))
	}
	if views[1].OrderID != "o-499" || views[499].OrderID != "o-001" {
		t.Fatalf("the list must run newest to oldest, got %q..%q", views[1].OrderID, views[499].OrderID)
	}
}

func TestOrdersPageNewestFirstUnderFiveHundredNotTruncated(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithAlerter(t, f, &detailAlerter{}, stateGetter{})
	for i := 0; i < 3; i++ {
		rec := seeded(itoa3(i))
		rec.OrderID = "o-" + itoa3(i)
		rec.CreatedAt = int64(i + 1)
		if err := f.ledger.Create(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	views, truncated, err := f.sampler.OrdersPaged(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if truncated {
		t.Fatalf("three orders must not report truncated, got %v", truncated)
	}
	if len(views) != 3 || views[0].OrderID != "o-002" || views[2].OrderID != "o-000" {
		t.Fatalf("three orders newest first, got %+v", views)
	}
}

var errMissingLookup = fmt.Errorf("daytona GetSandbox sb: dial tcp: connection refused")

func itoa3(i int) string {
	digits := []byte{'0', '0', '0'}
	digits[2] = byte('0' + i%10)
	digits[1] = byte('0' + (i/10)%10)
	digits[0] = byte('0' + (i/100)%10)
	return string(digits)
}
