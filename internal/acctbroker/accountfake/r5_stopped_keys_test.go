package accountfake

import (
	"context"
	"testing"
)

func TestNewFromReadsStoppedKeys(t *testing.T) {
	c := NewFrom(File{
		Keys: map[string]KeyEntry{
			"k1": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}},
		},
		Stopped:     map[string]string{"acc-9": "gone"},
		StoppedKeys: map[string]string{"k1": "key_revoked"},
	})
	v, err := c.Verdict(context.Background(), "acc-1", "pr-1", "k1")
	if err != nil {
		t.Fatal(err)
	}
	if v.Serve {
		t.Fatal("a key stopped in the fake file still serves")
	}
	if v.Reason != "key_revoked" {
		t.Fatalf("the verdict carries the wrong reason: %q", v.Reason)
	}
	v2, err := c.Verdict(context.Background(), "acc-9", "pr-9", "k-other")
	if err != nil {
		t.Fatal(err)
	}
	if v2.Serve {
		t.Fatal("a stopped account still serves")
	}
}
