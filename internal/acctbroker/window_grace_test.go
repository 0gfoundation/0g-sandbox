package acctbroker

import (
	"context"
	"net/http"
	"testing"
)

func TestAWindowIsTakenFromTwoMinutesBeforeTheOrderWasPlaced(t *testing.T) {
	const windowEnd = 1800000000
	for _, tc := range []struct {
		name    string
		placed  int64
		opened  int64
		verdict string
		billed  bool
	}{
		{"placed in the window, answered after its end", windowEnd - 10, windowEnd + 1, "continue", true},
		{"the provider's clock is two minutes behind", windowEnd + 120, windowEnd + 150, "continue", true},
		{"the window is older than the order", windowEnd + 121, windowEnd + 121, "stop", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUsageFixture(t)
			o := openOrder("ord-new", "prov-1", "sbx-new", "acc-1", "pr-1", "key-1")
			o.CreatedAt, o.OpenedAt = tc.placed, tc.opened
			if err := f.store.CreateOrder(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			_, items, code, answers := f.report(t, func(body map[string]any) {
				body["items"] = []map[string]any{{"sandbox_id": "sbx-new", "order_id": "ord-new", "account_id": "acc-1",
					"cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 15, "present": true, "closed": false}}
			})
			if code != http.StatusOK || answers["sbx-new"].Verdict != tc.verdict || (len(items) > 0) != tc.billed {
				t.Fatalf("code %d, answer %+v, %d items billed; want %s and billed=%v", code, answers["sbx-new"], len(items), tc.verdict, tc.billed)
			}
		})
	}
}

func TestAReportIsTakenFromTwoMinutesBeforeTheFirstListing(t *testing.T) {
	const windowEnd = 1800000000
	for listed, want := range map[int64]int{windowEnd - 30: http.StatusOK, windowEnd + 120: http.StatusOK, windowEnd + 121: http.StatusBadRequest} {
		f := newUsageFixture(t)
		l, err := f.store.GetListing(context.Background(), "prov-1")
		if err != nil {
			t.Fatal(err)
		}
		l.FirstListedAt = listed
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		if _, _, code, _ := f.report(t, nil); code != want {
			t.Errorf("listed %d s after the window's end: %d, want %d", listed-windowEnd, code, want)
		}
	}
}
