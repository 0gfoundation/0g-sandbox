package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

func userErrorSentence(body []byte) (sentence, code string, ok bool) {
	var answer struct {
		Error        string                 `json:"error"`
		Reason       string                 `json:"reason"`
		Field        string                 `json:"field"`
		Action       string                 `json:"action"`
		NeededMicros int64                  `json:"needed_micros"`
		LeftMicros   *int64                 `json:"left_micros"`
		ResetsAt     int64                  `json:"resets_at"`
		Excluded     map[string]json.Number `json:"excluded"`
		Tried        []struct {
			ProviderAppID string `json:"provider_app_id"`
			Status        int    `json:"status"`
			Error         string `json:"error"`
		} `json:"tried"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || answer.Error == "" {
		return "", "", false
	}
	goingOn := func(sentence string) string {
		if answer.ResetsAt > 0 {
			sentence += "; it goes on by itself on " + time.Unix(answer.ResetsAt, 0).Local().Format("2006-01-02 15:04")
		}
		return sentence
	}
	switch answer.Error {
	case "unauthorized":
		return "the signature was not accepted: check the clock and that --api is the right server", answer.Error, true
	case "unknown_key":
		return "this wallet has no 0G account: open one with it, or add it to yours", answer.Error, true
	case "verdict":
		if answer.Reason == "no_funds" {
			return goingOn("the account has no money left: top it up, then try again"), answer.Error, true
		}
		return goingOn("the account may not run sandboxes now: " + answer.Reason), answer.Error, true
	case "insufficient_balance":
		sentence := "the account's money does not cover ten minutes of this sandbox and of what it already runs"
		if answer.NeededMicros > 0 && answer.LeftMicros != nil {
			sentence += fmt.Sprintf(": needs $%s, has $%s", microsToDollars(answer.NeededMicros), microsToDollars(*answer.LeftMicros))
		} else if answer.NeededMicros > 0 {
			sentence = fmt.Sprintf("the account that pays has not enough money left: ten minutes of this sandbox need $%s", microsToDollars(answer.NeededMicros))
		}
		return sentence, answer.Error, true
	case "bad_request":
		if answer.Field == "" {
			return "", "", false
		}
		return "the server does not accept " + answer.Field, answer.Error, true
	case "not_found":
		return "this account has no such sandbox", answer.Error, true
	case "no_grant":
		return "the key has not allowed this app to do that (" + answer.Action + "), or its grant has ended", answer.Error, true
	case "grantee_not_allowed":
		return "the broker lets only the apps it names order for a key: grantee_apps in its /api/info", answer.Error, true
	case "payer_moved":
		return "the key that allowed this sandbox belongs to another account now: delete it from the account that pays for it, and create a new one", answer.Error, true
	case "superseded":
		return "the key took this grant back or replaced it while it was being stored: grant again if it is still wanted", answer.Error, true
	case "registry_unavailable":
		return "the broker cannot read the registry of the apps now, try again in a minute", answer.Error, true
	case "not_offered":
		return "the broker does not offer this route: into a sandbox it takes ssh-access, exec and toolbox requests, no websocket", answer.Error, true
	case "busy":
		return "too many transfers into sandboxes at the moment, eight for one account: try again in a second", answer.Error, true
	case "too_slow":
		return "the server waited too long for the rest of the request", answer.Error, true
	case "provider_answer_invalid":
		return "the provider's ssh answer was not understood", answer.Error, true
	case "create_failed":
		sentence := "no provider could create it"
		parts := make([]string, 0, len(answer.Tried))
		for _, p := range answer.Tried {
			switch {
			case p.Status == 0:
				parts = append(parts, p.ProviderAppID+" could not be reached")
			case p.Error == "":
				parts = append(parts, fmt.Sprintf("%s answered %d", p.ProviderAppID, p.Status))
			default:
				parts = append(parts, fmt.Sprintf("%s answered %d (%s)", p.ProviderAppID, p.Status, p.Error))
			}
		}
		if len(parts) > 0 {
			sentence += ": " + strings.Join(parts, ", ")
		}
		return sentence, answer.Error, true
	case "key_not_usable", "key_unusable":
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
			sentence += "; excluded: " + strings.Join(parts, ", ")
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

func statusFailure(action string, status int, body []byte) string {
	if sentence, code, ok := userErrorSentence(body); ok {
		return fmt.Sprintf("%s (%s)", sentence, code)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return fmt.Sprintf("%s: HTTP %d", action, status)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", action, status, body)
}
