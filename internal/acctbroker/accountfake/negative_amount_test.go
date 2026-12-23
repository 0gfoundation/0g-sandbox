package accountfake_test

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
	"github.com/0gfoundation/0g-sandbox/internal/acctbroker/accountfake"
)

func TestFakeRefusesNegativeAmount(t *testing.T) {
	f := accountfake.File{
		Keys:     map[string]accountfake.KeyEntry{"0xabc": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}}},
		Balances: map[string]int64{"acc-1": 1000000},
	}
	c := accountfake.NewFrom(f)
	items := []acctbroker.UsageItemReport{{
		EventID: "ev-neg", AccountID: "acc-1", PrincipalID: "pr-1",
		SKU: "sandbox.cpu", QuantityMicros: 100000, RateMicros: -100, AmountMicros: -10,
	}}
	outcomes, _, err := c.ReportUsage(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	if outcomes[0].Outcome != "rejected" {
		t.Fatalf("negative amount applied: %+v", outcomes[0])
	}
	if bal := c.Balance("acc-1"); bal != 1000000 {
		t.Fatalf("balance credited by a negative amount: %d", bal)
	}
}
