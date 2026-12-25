package acctbroker

import (
	"context"
	"strings"
	"testing"
)

func p2Plan(t *testing.T, f *usageFixture, query string, args ...any) []string {
	t.Helper()
	rows, err := f.store.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, notused int64
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestP2AnOrderWithoutAStoredVerdictIsReadByTheNextPass(t *testing.T) {
	f, c := p1Fixture(t)
	if _, err := f.store.db.Exec(`DELETE FROM triple_verdicts`); err != nil {
		t.Fatal(err)
	}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.verdictCalls == 0 {
		t.Fatal("the pass did not read the open order that had no stored verdict")
	}
	if !p1Serve(t, f, "acc-1", "pr-1", "key-1") {
		t.Fatal("the first verdict of a create was not stored by the pass")
	}
}

func TestP2OpenPayersComeFromOrdersWithTheStoredTimeOrZero(t *testing.T) {
	f, _ := p1Fixture(t)
	now := f.br.Now().Unix()
	if _, err := f.store.db.Exec(`DELETE FROM triple_verdicts WHERE key_id='key-2'`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE triple_verdicts SET refreshed_at=? WHERE key_id='key-1'`, now-500); err != nil {
		t.Fatal(err)
	}
	payers, err := f.store.OpenOrderPayers(context.Background(), now-1000)
	if err != nil {
		t.Fatal(err)
	}
	want := []payer{
		{account: "acc-2", principal: "pr-2", key: "key-2", address: "", refreshedAt: 0},
		{account: "acc-1", principal: "pr-1", key: "key-1", address: "", refreshedAt: now - 500},
	}
	if len(payers) != len(want) {
		t.Fatalf("open payers = %v, want %v", payers, want)
	}
	for i := range want {
		if payers[i] != want[i] {
			t.Fatalf("open payer %d = %+v, want %+v", i, payers[i], want[i])
		}
	}
}

func TestP2TheOpenPayerQueryUsesAnIndexAndSkipsClosedOrders(t *testing.T) {
	f, _ := p1Fixture(t)
	now := f.br.Now().Unix()
	seedOrderTriple(t, f, "ord-closed", "prov-1", "sbx-closed", "acc-3", "pr-3", "key-3", OrderClosed, now)
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-3",
		PrincipalID: "pr-3", KeyID: "key-3", Serve: false, Reason: "old", RefreshedAt: now - 3600}); err != nil {
		t.Fatal(err)
	}
	plan := p2Plan(t, f, openOrderPayersQuery, string(OrderOpen), now-300)
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "USING INDEX orders_open_payers") {
		t.Fatalf("the open payer query does not use the open-order index:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN orders") {
		t.Fatalf("the open payer query scans the orders table:\n%s", joined)
	}
	payers, err := f.store.OpenOrderPayers(context.Background(), now-300)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range payers {
		if p.account == "acc-3" {
			t.Fatalf("a closed order's payer was read: %+v", p)
		}
	}
}
