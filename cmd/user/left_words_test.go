package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestAccountSaysTheTruthAboutMoneyItIsNotAllowedToShow(t *testing.T) {
	f := newCLIFixture(t)
	for name, tc := range map[string]struct {
		args    []string
		answer  string
		has     []string
		missing []string
	}{
		"no amount, the account pays for itself": {
			args: []string{"account"},
			answer: `{"account_id":"acc-1","principal_id":"pr-1","sponsored":false,"left_micros":null,` +
				`"running_hourly_micros":0,"spent":{"today_micros":0,"month_micros":0},"sandboxes":[]}`,
			has:     []string{"Left: Only the account's owner sees what is left"},
			missing: []string{"no limit"},
		},
		"no amount, another account pays": {
			args:    []string{"account"},
			answer:  `{"account_id":"acc-1","principal_id":"pr-1","sponsored":true,"left_micros":null,"sandboxes":[]}`,
			has:     []string{"Paid by: another 0G account"},
			missing: []string{"no limit", "Left:"},
		},
		"an amount, the account pays for itself": {
			args:    []string{"account"},
			answer:  `{"account_id":"acc-1","principal_id":"pr-1","sponsored":false,"left_micros":5000000,"sandboxes":[]}`,
			has:     []string{"Left: $5.0000"},
			missing: nil,
		},
		"what it holds, and the share for sandboxes": {
			args:    []string{"account"},
			answer:  `{"account_id":"acc-1","principal_id":"pr-1","sponsored":false,"balance_micros":19962609,"left_micros":4990652,"sandboxes":[]}`,
			has:     []string{"Balance: $19.9626\nFor sandboxes now: $4.9907\n"},
			missing: []string{"Left:"},
		},
		"it owes": {
			args:    []string{"account"},
			answer:  `{"account_id":"acc-1","principal_id":"pr-1","sponsored":false,"balance_micros":-1500,"left_micros":0,"sandboxes":[]}`,
			has:     []string{"Balance: -$0.0015\nFor sandboxes now: $0.0000\n"},
			missing: []string{"Left:"},
		},
		"what it holds, and no limit for sandboxes": {
			args:    []string{"account"},
			answer:  `{"account_id":"acc-1","principal_id":"pr-1","sponsored":false,"balance_micros":19962609,"left_micros":null,"sandboxes":[{"id":"sbx-1","state":"started"},{"id":"sbx-2","state":"stopped","account_id":"acc-2"}]}`,
			has:     []string{"Balance: $19.9626\n", "Open sandboxes: 2\n  sbx-1  started\n  sbx-2  stopped  paid by account acc-2\n"},
			missing: []string{"Left:", "For sandboxes now"},
		},
		"an amount, another account pays": {
			args:    []string{"account"},
			answer:  `{"account_id":"acc-1","principal_id":"pr-1","sponsored":true,"left_micros":5000000,"sandboxes":[]}`,
			has:     []string{"Paid by: another 0G account"},
			missing: []string{"Left:"},
		},
	} {
		url, _ := aServer(t, aBrokerSays, http.StatusOK, tc.answer)
		out, err := runCLI(t, f, append(tc.args, "--api", url, "--key", f.keyHex)...)
		if err != nil {
			t.Errorf("%s: %v: %s", name, err, out)
			continue
		}
		for _, want := range tc.has {
			if !strings.Contains(out, want) {
				t.Errorf("%s: says %q, want %q", name, out, want)
			}
		}
		for _, gone := range tc.missing {
			if strings.Contains(out, gone) {
				t.Errorf("%s: says %q, want no %q", name, out, gone)
			}
		}
	}
}

func TestAccountOnBehalfOfSaysNothingAboutAnAmountItDoesNotHave(t *testing.T) {
	f := newCLIFixture(t)
	for name, tc := range map[string]struct {
		answer  string
		has     []string
		missing []string
	}{
		"no amount, the account pays for itself": {
			answer:  `{"serve":true,"reason":"","left_micros":null,"sponsored":false}`,
			has:     []string{"May run sandboxes: yes"},
			missing: []string{"Left:", "no limit"},
		},
		"no amount, another account pays": {
			answer:  `{"serve":true,"reason":"","left_micros":null,"sponsored":true}`,
			has:     []string{"May run sandboxes: yes"},
			missing: []string{"Left:", "no limit"},
		},
		"an amount, the account pays for itself": {
			answer:  `{"serve":true,"reason":"","left_micros":5000000,"sponsored":false}`,
			has:     []string{"Left: $5.0000"},
			missing: nil,
		},
		"an amount, another account pays": {
			answer:  `{"serve":true,"reason":"","left_micros":5000000,"sponsored":true}`,
			has:     []string{"May run sandboxes: yes"},
			missing: []string{"Left:"},
		},
	} {
		url, _ := aServer(t, aBrokerSays, http.StatusOK, tc.answer)
		out, err := runCLI(t, f, "account", "--api", url, "--key", f.keyHex, "--on-behalf-of", paidBy)
		if err != nil {
			t.Errorf("%s: %v: %s", name, err, out)
			continue
		}
		for _, want := range tc.has {
			if !strings.Contains(out, want) {
				t.Errorf("%s: says %q, want %q", name, out, want)
			}
		}
		for _, gone := range tc.missing {
			if strings.Contains(out, gone) {
				t.Errorf("%s: says %q, want no %q", name, out, gone)
			}
		}
	}
}
