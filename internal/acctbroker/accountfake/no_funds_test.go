package accountfake

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

func TestAnAccountWithoutMoneyIsNotServed(t *testing.T) {
	c := NewFrom(File{
		Keys: map[string]KeyEntry{
			"0xk1": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}},
		},
		Balances: map[string]int64{"acc-1": 100, "acc-0": 0, "acc-9": 0},
		Stopped:  map[string]string{"acc-9": "closed"},
	})
	verdict := func(account string) acctbroker.Verdict {
		t.Helper()
		v, err := c.Verdict(context.Background(), account, "pr-1", "0xk1")
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := verdict("acc-1"); !v.Serve || *v.Scopes[0].LeftMicros != 100 {
		t.Fatalf("an account with money: %+v, %d left", v, *v.Scopes[0].LeftMicros)
	}
	if v := verdict("acc-0"); v.Serve || v.Reason != "no_funds" {
		t.Fatalf("an account with nothing: %+v", v)
	}
	if v := verdict("acc-9"); v.Serve || v.Reason != "closed" {
		t.Fatalf("a closed account keeps its own reason: %+v", v)
	}

	_, verdicts, err := c.ReportUsage(context.Background(), []acctbroker.UsageItemReport{{EventID: "e1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "0xk1", SKU: "cpu", QuantityMicros: 1_000_000, RateMicros: 150, AmountMicros: 150}})
	if err != nil {
		t.Fatal(err)
	}
	if len(verdicts) != 1 || verdicts[0].Serve || verdicts[0].Reason != "no_funds" {
		t.Fatalf("the answer to the charge that spent the last money: %+v", verdicts)
	}
	if left := *verdicts[0].Scopes[0].LeftMicros; left != 0 {
		t.Fatalf("%d left: a remainder is never negative", left)
	}
	if b := c.Balance("acc-1"); b != -50 {
		t.Fatalf("the balance keeps what is owed: %d", b)
	}
	if v := verdict("acc-1"); v.Serve || *v.Scopes[0].LeftMicros != 0 {
		t.Fatalf("afterwards: %+v", v)
	}
}
