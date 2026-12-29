package main

import (
	"strings"
	"testing"
)

func TestUserErrorsSayWhatAPersonCanDo(t *testing.T) {
	tests := []struct {
		code string
		body string
		says string
	}{
		{"unauthorized", `{"error":"unauthorized"}`,
			"the signature was not accepted: check the clock and that --api is the right server"},
		{"unknown_key", `{"error":"unknown_key"}`, "this wallet has no 0G account: open one with it, or add it to yours"},
		{"key_not_usable", `{"error":"key_not_usable"}`,
			"this key is expired, suspended, or not allowed to use sandboxes"},
		{"no_provider", `{"error":"no_provider","excluded":{"snapshot":2,"providers":1}}`,
			"no provider can serve this create; excluded: providers=1, snapshot=2"},
		{"no_provider", `{"error":"no_provider"}`, "no provider can serve this create"},
		{"size_mismatch", `{"error":"size_mismatch"}`,
			"the provider created the sandbox with a different size than ordered"},
		{"rate_mismatch", `{"error":"rate_mismatch"}`,
			"the price changed: read listings again and repeat the create"},
		{"provider_unreachable", `{"error":"provider_unreachable"}`, "the provider cannot be reached"},
		{"account_unavailable", `{"error":"account_unavailable"}`,
			"the account service did not answer, try again later"},
		{"create_unanswered", `{"error":"create_unanswered"}`,
			"the provider did not answer the create in time: look at list in a few minutes before you create again; a sandbox that still appears is removed by the broker"},
		{"no_grant", `{"error":"no_grant","action":"start"}`, "the key has not allowed this app to do that (start), or its grant has ended"},
		{"grantee_not_allowed", `{"error":"grantee_not_allowed"}`, "the broker lets only the apps it names order for a key"},
		{"payer_moved", `{"error":"payer_moved"}`, "the key that allowed this sandbox belongs to another account now"},
		{"superseded", `{"error":"superseded"}`, "the key took this grant back or replaced it while it was being stored"},
		{"registry_unavailable", `{"error":"registry_unavailable"}`, "try again in a minute"},
	}
	for _, tc := range tests {
		sentence, code, ok := userErrorSentence([]byte(tc.body))
		if !ok || code != tc.code {
			t.Fatalf("%s: ok=%v code=%q", tc.code, ok, code)
		}
		if !strings.Contains(sentence, tc.says) {
			t.Fatalf("%s said %q, want it to say %q", tc.code, sentence, tc.says)
		}
	}
}

func TestUserErrorsIgnoreWhatTheyDoNotKnow(t *testing.T) {
	for _, body := range []string{`{"error":"internal_error"}`, `{"error":""}`, `{"error":null}`, `{}`, `not json`, ``} {
		if _, _, ok := userErrorSentence([]byte(body)); ok {
			t.Fatalf("%q was explained", body)
		}
	}
}

func TestStatusFailurePrintsStatusAndTextAsBefore(t *testing.T) {
	if got := statusFailure("list sandboxes", 500, []byte(`{"error":"internal_error"}`)); got != `list sandboxes: HTTP 500: {"error":"internal_error"}` {
		t.Fatalf("an unknown code printed %q", got)
	}
	if got := statusFailure("list sandboxes", 502, []byte(`gateway is gone`)); got != "list sandboxes: HTTP 502: gateway is gone" {
		t.Fatalf("a text body printed %q", got)
	}
	if got := statusFailure("list sandboxes", 502, nil); got != "list sandboxes: HTTP 502" {
		t.Fatalf("an empty body printed %q", got)
	}
	if got := statusFailure("list sandboxes", 502, []byte("  \n")); got != "list sandboxes: HTTP 502" {
		t.Fatalf("a blank body printed %q", got)
	}
}
