package accountfake

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

func TestASponsorPaysAndAKeyHasAnIDOfItsOwn(t *testing.T) {
	ctx := context.Background()
	c := NewFrom(File{
		Keys:     map[string]KeyEntry{"0xABC": {AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Role: "member", Products: []string{"sandbox"}}},
		Balances: map[string]int64{"acc-1": 0, "acc-boss": 5_000},
		Sponsors: map[string]string{"acc-1": "acc-boss"},
	})
	key, err := c.LookupKey(ctx, "0xabc")
	if err != nil || key.KeyID != "key-1" || key.Role != "member" || key.Verdict == nil {
		t.Fatalf("%+v %v", key, err)
	}
	if v := key.Verdict; !v.Serve || v.AccountID != "acc-1" || v.PayerID != "acc-boss" || *v.LeftMicros("payer", "acc-boss") != 5_000 {
		t.Fatalf("%+v", v)
	}
	outcomes, _, err := c.ReportUsage(ctx, []acctbroker.UsageItemReport{{EventID: "e1", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		SKU: "cpu", QuantityMicros: 1_000_000, RateMicros: 4_000, AmountMicros: 4_000}})
	if err != nil || outcomes[0].Outcome != "applied" {
		t.Fatalf("%+v %v", outcomes, err)
	}
	if got, own := c.Balance("acc-boss"), c.Balance("acc-1"); got != 1_000 || own != 0 {
		t.Fatalf("the sponsor has %d, the account %d", got, own)
	}
	c.SetSponsor("acc-1", "")
	if v, _ := c.Verdict(ctx, "acc-1", "pr-1", "key-1"); v.Serve || v.Reason != "no_funds" || v.PayerID != "acc-1" {
		t.Fatalf("%+v", v)
	}
}
