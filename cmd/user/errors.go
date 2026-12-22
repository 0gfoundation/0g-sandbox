package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

func userErrorSentence(body []byte) (sentence, code string, ok bool) {
	var answer struct {
		Error    string                 `json:"error"`
		Excluded map[string]json.Number `json:"excluded"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || answer.Error == "" {
		return "", "", false
	}
	switch answer.Error {
	case "unauthorized":
		return "the signature was not accepted: check the clock and that --api is the right server", answer.Error, true
	case "unknown_key":
		return "no 0G account knows this key", answer.Error, true
	case "key_not_usable":
		return "this key is expired, suspended, or not allowed to use sandboxes", answer.Error, true
	case "no_provider":
		sentence := "no provider can serve this create"
		if len(answer.Excluded) > 0 {
			names := make([]string, 0, len(answer.Excluded))
			for name := range answer.Excluded {
				names = append(names, name)
			}
			sort.Strings(names)
			parts := make([]string, 0, len(names))
			for _, name := range names {
				parts = append(parts, fmt.Sprintf("%s=%s", name, answer.Excluded[name].String()))
			}
			sentence += "; excluded: " + joinComma(parts)
		}
		return sentence, answer.Error, true
	case "size_mismatch":
		return "the provider created the sandbox with a different size than ordered", answer.Error, true
	case "rate_mismatch":
		return "the price changed: read listings again and repeat the create", answer.Error, true
	case "provider_unreachable":
		return "the provider cannot be reached", answer.Error, true
	case "account_unavailable":
		return "the account service did not answer, try again later", answer.Error, true
	case "create_unanswered":
		return "the provider did not answer the create in time: look at list in a few minutes before you create again; a sandbox that still appears is removed by the broker", answer.Error, true
	}
	return "", "", false
}

func joinComma(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}

func statusFailure(action string, status int, body []byte) string {
	if sentence, code, ok := userErrorSentence(body); ok {
		return fmt.Sprintf("%s (%s)", sentence, code)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return fmt.Sprintf("%s: HTTP %d", action, status)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", action, status, body)
}
