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
	if !IsAccount(map[string]string{"0g-billing": "account"}) {
		t.Error("account label must be account mode")
	}
	if IsAccount(map[string]string{"0g-billing": "chain"}) {
		t.Error("chain label must not be account mode")
	}
	if IsAccount(nil) {
		t.Error("no labels must not be account mode")
	}
}
