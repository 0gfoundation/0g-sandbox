package main

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUserErrorsNameTheAccountThatPaysAndWhenItGoesOn(t *testing.T) {
	future := time.Now().Add(24 * time.Hour).Unix()
	when := time.Unix(future, 0).Local().Format("2006-01-02 15:04")
	for _, tc := range []struct{ code, body, says, notSays string }{
		{"insufficient_balance", `{"error":"insufficient_balance","needed_micros":27620}`,
			"the account that pays has not enough money left: ten minutes of this sandbox need $0.0276",
			"has $"},
		{"insufficient_balance", `{"error":"insufficient_balance","needed_micros":27620,"left_micros":null}`,
			"the account that pays has not enough money left: ten minutes of this sandbox need $0.0276",
			"has $"},
		{"verdict", `{"error":"verdict","reason":"sponsor_cap","resets_at":` + strconv.FormatInt(future, 10) + `}`,
			"the account may not run sandboxes now: sponsor_cap; it goes on by itself on " + when,
			""},
		{"verdict", `{"error":"verdict","reason":"no_funds","resets_at":` + strconv.FormatInt(future, 10) + `}`,
			"the account has no money left: top it up, then try again; it goes on by itself on " + when,
			""},
	} {
		sentence, code, ok := userErrorSentence([]byte(tc.body))
		if !ok || code != tc.code {
			t.Errorf("%s: ok=%v code=%q", tc.body, ok, code)
			continue
		}
		if !strings.Contains(sentence, tc.says) {
			t.Errorf("%s said %q, want it to say %q", tc.body, sentence, tc.says)
		}
		if tc.notSays != "" && strings.Contains(sentence, tc.notSays) {
			t.Errorf("%s said %q, which tells what the account has", tc.body, sentence)
		}
	}
	sentence, _, _ := userErrorSentence([]byte(`{"error":"verdict","reason":"sponsor_cap","resets_at":0}`))
	if strings.Contains(sentence, "goes on by itself") {
		t.Errorf("a resets_at of 0 says it goes on by itself: %q", sentence)
	}
}

func TestAccountSaysWhoPaysAndWhatIsLeft(t *testing.T) {
	f := newCLIFixture(t)
	future := time.Now().Add(24 * time.Hour).Unix()
	when := time.Unix(future, 0).Local().Format("2006-01-02 15:04")
	wallet := "0x111122223333444455556666777788889999aaaa"
	for name, tc := range map[string]struct {
		answer  string
		has     []string
		missing []string
	}{
		"an account another one pays for": {
			answer: `{"account_id":"acc-1","principal_id":"pr-1","key_address":"` + wallet + `","sponsored":true,"resets_at":` +
				strconv.FormatInt(future, 10) + `,"left_micros":null,"running_hourly_micros":0,"spent":{"today_micros":0,"month_micros":0},"sandboxes":[]}`,
			has: []string{
				"Account acc-1, principal pr-1",
				"Wallet: " + wallet,
				"Paid by: another 0G account",
				"Goes on by itself: " + when,
			},
			missing: []string{"Left:"},
		},
		"an account that pays for itself whose money is not shown to this key": {
			answer: `{"account_id":"acc-1","principal_id":"pr-1","key_address":"` + wallet + `","sponsored":false,"resets_at":0,"left_micros":null,` +
				`"running_hourly_micros":0,"spent":{"today_micros":0,"month_micros":0},"sandboxes":[]}`,
			has:     []string{"Left: Only the account's owner sees what is left", "Wallet: " + wallet},
			missing: []string{"Goes on by itself", "another 0G account", "no limit"},
		},
		"an older broker": {
			answer: `{"account_id":"acc-1","principal_id":"pr-1","serve":true,"reason":"","left_micros":5000000,"running_hourly_micros":82860,` +
				`"spent":{"today_micros":421870,"month_micros":12406310},"sandboxes":[{"id":"sbx-1","state":"started"}]}`,
			has:     []string{"Left: $5.0000", "Running: $0.0829 per hour", "Open sandboxes: 1"},
			missing: []string{"Wallet:", "Paid by:", "Goes on by itself", "no limit"},
		},
	} {
		url, _ := aServer(t, aBrokerSays, http.StatusOK, tc.answer)
		out, err := runCLI(t, f, "account", "--api", url, "--key", f.keyHex)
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

func TestAccountOnBehalfKeepsItsLinesWithTheNewLeftRule(t *testing.T) {
	f := newCLIFixture(t)
	for name, tc := range map[string]struct {
		answer  string
		has     []string
		missing []string
	}{
		"money not shown to this key": {
			answer:  `{"serve":true,"reason":"","left_micros":null}`,
			has:     []string{"May run sandboxes: yes\n"},
			missing: []string{"Left:", "no limit", "Wallet:", "Paid by:", "Goes on by itself"},
		},
		"another account pays": {
			answer:  `{"serve":false,"reason":"sponsor_cap","left_micros":5000000,"sponsored":true}`,
			has:     []string{"May run sandboxes: no (sponsor_cap)\n"},
			missing: []string{"Left:"},
		},
		"an older broker": {
			answer:  `{"serve":true,"reason":"","left_micros":5000000}`,
			has:     []string{"May run sandboxes: yes\nLeft: $5.0000\n"},
			missing: nil,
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

func TestAccountJsonStaysTheBrokersAnswer(t *testing.T) {
	f := newCLIFixture(t)
	answer := `{"account_id":"acc-1","sponsored":true,"left_micros":null}`
	url, _ := aServer(t, aBrokerSays, http.StatusOK, answer)
	out, err := runCLI(t, f, "account", "--api", url, "--key", f.keyHex, "--json")
	if err != nil || !strings.HasPrefix(out, answer+"\n") {
		t.Errorf("--json: %v, says %q", err, out)
	}
}
