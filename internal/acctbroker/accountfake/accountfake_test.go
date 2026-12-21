package accountfake

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

func TestClientBehavesLikeAccount(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "account.json")
	raw, _ := json.Marshal(File{
		Keys: map[string]KeyEntry{
			"0xabc": {AccountID: "acc-1", PrincipalID: "pr-1", Products: []string{"sandbox"}},
		},
		Balances:    map[string]int64{"acc-1": 5000},
		FailReports: 1,
	})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key, err := c.LookupKey(ctx, "0xabc")
	if err != nil || key.AccountID != "acc-1" || key.KeyID != "0xabc" || len(key.Products) != 1 {
		t.Fatalf("key = %+v %v", key, err)
	}
	if _, err := c.LookupKey(ctx, "0xdef"); err == nil {
		t.Fatal("unknown key accepted")
	}
	items := []acctbroker.UsageItemReport{{
		EventID: "ev-1", AccountID: "acc-1", AmountMicros: 300,
	}}
	if err := c.ReportUsage(ctx, items); err == nil {
		t.Fatal("injected failure missing")
	}
	if bal := c.Balance("acc-1"); bal != 5000 {
		t.Fatalf("balance after failed report = %d", bal)
	}
	if err := c.ReportUsage(ctx, items); err != nil {
		t.Fatal(err)
	}
	if bal := c.Balance("acc-1"); bal != 4700 {
		t.Fatalf("balance = %d", bal)
	}
	if err := c.ReportUsage(ctx, items); err != nil {
		t.Fatal(err)
	}
	if bal := c.Balance("acc-1"); bal != 4700 {
		t.Fatalf("double-send reduced twice: %d", bal)
	}
	c.PushEvent(FeedEvent{AccountID: "acc-1", Type: "stop", Reason: "non_payment"})
	events, cursor, err := c.Feed(ctx, "")
	if err != nil || len(events) != 1 || cursor != "0" {
		t.Fatalf("feed = %v %s %v", events, cursor, err)
	}
	if events[0].Type != "stop" || events[0].Reason != "non_payment" {
		t.Fatalf("event = %+v", events[0])
	}
	more, next, err := c.Feed(ctx, cursor)
	if err != nil || len(more) != 0 {
		t.Fatalf("second feed = %v %s %v", more, next, err)
	}
	c.SetStopped("acc-1", true, "non_payment")
	v, err := c.Verdict(ctx, "acc-1", "pr-1", "0xabc")
	if err != nil {
		t.Fatal(err)
	}
	if v.Serve {
		t.Fatal("serve after stop event")
	}
	if v.Reason != "non_payment" {
		t.Fatalf("reason = %s", v.Reason)
	}
	c.SetStopped("acc-1", false, "")
	v2, _ := c.Verdict(ctx, "acc-1", "pr-1", "0xabc")
	if !v2.Serve {
		t.Fatal("resume failed")
	}
	if v2.Scopes[0].LeftMicros == nil || *v2.Scopes[0].LeftMicros != 4700 {
		t.Fatalf("scope left = %v", v2.Scopes[0].LeftMicros)
	}
	c.SetReclaim("acc-1", true)
	ok, _ := c.ReclaimCheck(ctx, "acc-1")
	if !ok {
		t.Fatal("reclaim false")
	}
	ids := c.AppliedEventIDs()
	if !ids["ev-1"] || len(ids) != 1 {
		t.Fatalf("applied = %v", ids)
	}
}
