package main

import (
	"strings"
	"testing"
)

func TestUserErrorsAboutMoneyAndWhatIsNotOffered(t *testing.T) {
	for _, tc := range []struct{ code, body, says string }{
		{"verdict", `{"error":"verdict","reason":"no_funds"}`, "the account has no money left: top it up, then try again"},
		{"verdict", `{"error":"verdict","reason":"sponsor_cap"}`, "the account may not run sandboxes now: sponsor_cap"},
		{"insufficient_balance", `{"error":"insufficient_balance"}`,
			"the account's money does not cover ten minutes of this sandbox and of what it already runs"},
		{"insufficient_balance", `{"error":"insufficient_balance","needed_micros":27620,"left_micros":14000}`,
			"needs $0.0276, has $0.0140"},
		{"key_unusable", `{"error":"key_unusable"}`, "this key is expired, suspended, or not allowed to use sandboxes"},
		{"bad_request", `{"error":"bad_request","field":"autoStopInterval"}`, "the server does not accept autoStopInterval"},
		{"not_found", `{"error":"not_found"}`, "this account has no such sandbox"},
		{"not_offered", `{"error":"not_offered"}`, "account sandboxes have no exec, toolbox or SSH"},
		{"create_failed", `{"error":"create_failed","tried":[{"provider_app_id":"prov-1","status":503,"error":"no runner"},{"provider_app_id":"prov-2","status":0,"error":""}]}`,
			"no provider could create it: prov-1 answered 503 (no runner), prov-2 could not be reached"},
		{"create_failed", `{"error":"create_failed"}`, "no provider could create it"},
	} {
		sentence, code, ok := userErrorSentence([]byte(tc.body))
		if !ok || code != tc.code {
			t.Errorf("%s: ok=%v code=%q", tc.body, ok, code)
			continue
		}
		if !strings.Contains(sentence, tc.says) {
			t.Errorf("%s said %q, want it to say %q", tc.body, sentence, tc.says)
		}
	}
	if _, _, ok := userErrorSentence([]byte(`{"error":"bad_request"}`)); ok {
		t.Error("a bad_request that names no field was explained")
	}
}
