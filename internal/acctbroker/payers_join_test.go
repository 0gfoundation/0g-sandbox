package acctbroker

import (
	"context"
	"fmt"
	"testing"
)

func TestAPayerWithManySandboxesIsReadOncePerPass(t *testing.T) {
	f, c := p1Fixture(t)
	c.keys["0xwallet-a"] = p1UsableKey(Verdict{Serve: true, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1"})
	p1Wallet(t, f, "ord-1", "0xwallet-a")
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("many-%d", i)
		p4SeedOrder(t, f, "ord-"+id, "sbx-"+id, "acc-1", "pr-1", "key-1", "0xwallet-a")
	}
	p4SeedOrder(t, f, "ord-old", "sbx-old", "acc-1", "pr-1", "key-1", "")
	if _, err := f.store.db.Exec(`UPDATE orders SET opened_at=?`, f.br.Now().Unix()-3600); err != nil {
		t.Fatal(err)
	}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	mine := 0
	for _, address := range c.lookups {
		if address == "0xwallet-a" {
			mine++
		}
	}
	if mine != 1 {
		t.Fatalf("a payer with seven sandboxes was looked up %d times in one pass, want once", mine)
	}
}
