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
		Balances:    map[string]int64{"acc-1": 1000, "acc-9": 1000},
		Stopped:     map[string]string{"acc-9": "gone"},
		StoppedKeys: map[string]string{"k1": "key_revoked"},
	})
	v, err := c.Verdict(context.Background(), "acc-1", "pr-1", "k1")
	if err != nil {
		t.Fatal(err)
	}
	if !v.Serve {
		t.Fatalf("a key stopped in the fake file keeps a serving verdict: %+v", v)
	}
	k, err := c.LookupKey(context.Background(), "k1")
	if err != nil {
		t.Fatal(err)
	}
	if !k.Suspended {
		t.Fatal("a stopped key is only told by the lookup")
	}
	v2, err := c.Verdict(context.Background(), "acc-9", "pr-9", "k-other")
	if err != nil {
		t.Fatal(err)
	}
	if v2.Serve || v2.Reason != "gone" {
		t.Fatalf("a stopped account still serves: %+v", v2)
	}
}
