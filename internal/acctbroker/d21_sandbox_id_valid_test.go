package acctbroker

import (
	"strings"
	"testing"
)

func TestSandboxIDValidAcceptsOnlyPlainShortIDs(t *testing.T) {
	ok := []string{"a", "0", "abc123", "a.b-c_d", "A-Z", "9z", strings.Repeat("a", 128)}
	for _, id := range ok {
		if !validSandboxID(id) {
			t.Errorf("validSandboxID(%q) = false, want true", id)
		}
	}
	bad := []string{
		"", ".a", "_a", "-a", "a/b", "a?b", "../x", "a b", "é", "a\x00",
		strings.Repeat("a", 129), strings.Repeat("a", 40<<10), strings.Repeat("é", 6<<10),
	}
	for _, id := range bad {
		if validSandboxID(id) {
			t.Errorf("validSandboxID(%q) = true, want false", id)
		}
	}
}
