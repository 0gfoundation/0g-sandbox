package billingmode

import "testing"

func TestMode(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{"no labels", nil, ""},
		{"absent", map[string]string{"x": "y"}, ""},
		{"account", map[string]string{"0g-billing": "account"}, "account"},
		{"case-insensitive key and value", map[string]string{"0G-BILLING": "Account"}, "account"},
		{"chain", map[string]string{"0g-billing": ""}, ""},
		{"trailing space", map[string]string{"0g-billing": " account "}, "account"},
	}
	for _, tc := range cases {
		if got := Mode(tc.labels); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestIsAccount(t *testing.T) {
	acct := map[string]string{"daytona-owner": "acct:acc-1", "0g-billing": "account"}
	if !IsAccount(acct) {
		t.Error("an acct:-owned sandbox with the account label must be account mode")
	}
	wallet := map[string]string{"daytona-owner": "0xW", "0g-billing": "account"}
	if IsAccount(wallet) {
		t.Error("a wallet-owned sandbox carrying the account label must stay a chain sandbox")
	}
	if IsAccount(map[string]string{"0g-billing": "account"}) {
		t.Error("the account label without an acct: owner must not be account mode")
	}
	if IsAccount(map[string]string{"0g-billing": "chain"}) {
		t.Error("chain label must not be account mode")
	}
	if IsAccount(map[string]string{"daytona-owner": "acct:acc-1"}) {
		t.Error("an acct: owner without the label must not be account mode")
	}
	if IsAccount(nil) {
		t.Error("no labels must not be account mode")
	}
}
