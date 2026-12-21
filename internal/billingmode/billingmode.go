package billingmode

import "strings"

const Label = "0g-billing"

// Mode returns a sandbox's billing mode from its labels: "account" for the
// account route, "" for the chain (wallet) route. One function decides this
// for every caller: the proxy's owner checks and list filter, the chain
// generator's billable set, the legacy broker hooks and the account ledger
// sampler. A sandbox without the label is a chain sandbox.
func Mode(labels map[string]string) string {
	v, ok := labels[Label]
	if !ok {
		for k, val := range labels {
			if strings.EqualFold(k, Label) {
				v = val
				break
			}
		}
	}
	return strings.ToLower(strings.TrimSpace(v))
}

// IsAccount reports whether the labels describe an account-route sandbox.
func IsAccount(labels map[string]string) bool {
	return Mode(labels) == "account"
}
