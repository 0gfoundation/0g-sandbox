package acctbroker

import (
	"context"
	"testing"
	"time"
)

func TestTheStopCapHoldsUnderTheNamesTheServiceTakes(t *testing.T) {
	f := newUsageFixture(t)
	now := f.br.Now().Unix()
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		Reason: "no_funds", RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	for i := int64(0); i < 9; i++ {
		ws := now - 540 + 60*i
		f.br.Now = func() time.Time { return time.Unix(ws+65, 0) }
		items, answer := k7Report(t, f.br, ws)
		if answer.Verdict != "stop" {
			t.Fatalf("minute %d answered %+v, want stop", i, answer)
		}
		if countSKU(items, "disk") != 1 {
			t.Fatalf("minute %d: the disk charge is not named disk: %+v", i, items)
		}
		for _, it := range items {
			if it.SKU == "disk" && it.Unit != "1000 GB-minutes" {
				t.Fatalf("the unit of the disk charge changed: %+v", it)
			}
		}
		if i < 7 != (countSKU(items, "cpu") == 1 && countSKU(items, "mem") == 1) {
			t.Fatalf("minute %d of a provider that ignores a stop: %+v", i, items)
		}
	}
}
