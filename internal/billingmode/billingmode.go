package billingmode

import "strings"

const (
	Label = "0g-billing"

	OwnerLabel  = "daytona-owner"
	OwnerPrefix = "acct:"
)

func value(labels map[string]string, key string) string {
	v, ok := labels[key]
	if !ok {
		for k, val := range labels {
			if strings.EqualFold(k, key) {
				v = val
				break
			}
		}
	}
	return v
}

func Mode(labels map[string]string) string {
	return strings.ToLower(strings.TrimSpace(value(labels, Label)))
}

func IsAccount(labels map[string]string) bool {
	if Mode(labels) != "account" {
		return false
	}
	return strings.HasPrefix(value(labels, OwnerLabel), OwnerPrefix)
}

func IsAccountSandbox(labels map[string]string, ledgerRecord bool) bool {
	return IsAccount(labels) || ledgerRecord
}
