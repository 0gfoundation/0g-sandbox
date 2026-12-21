package billingmode

import "strings"

const Label = "0g-billing"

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

func IsAccount(labels map[string]string) bool {
	return Mode(labels) == "account"
}
