package acctbroker

import (
	"net/http"
	"strings"
	"testing"
)

func TestThePayersOrdersAreFoundByAnIndex(t *testing.T) {
	store, _, _ := p2PayerStore(t)
	for name, query := range map[string]string{"orders": payerOrdersQuery, "newest minutes": payerWindowsQuery} {
		args := []any{string(OrderPlacing), string(OrderOpen), "acc-boss", "acc-boss"}
		if name == "newest minutes" {
			args = append([]any{comingUpSecs}, args...)
		}
		rows, err := store.db.Query("EXPLAIN QUERY PLAN "+query, args...)
		if err != nil {
			t.Fatal(err)
		}
		var steps []string
		for rows.Next() {
			var id, parent, unused int
			var step string
			if err := rows.Scan(&id, &parent, &unused, &step); err != nil {
				t.Fatal(err)
			}
			steps = append(steps, step)
			if strings.HasPrefix(step, "SCAN") {
				t.Errorf("%s: a whole table is read: %s", name, step)
			}
		}
		rows.Close()
		if len(steps) == 0 {
			t.Errorf("%s: no plan", name)
		}
		t.Logf("%s:\n  %s", name, strings.Join(steps, "\n  "))
	}
}

func TestAPayerWithoutANameIsTheAccountItself(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	own := p2AddSponsoredMember(f, "acc-self", "", 2*cost-1)
	key := f.accounts.keys[own.addr]
	key.Role = "owner"
	f.accounts.keys[own.addr] = key
	if code, parsed := p2Create(f, own, "first"); code != http.StatusOK {
		t.Fatalf("the first: %d %v", code, parsed)
	}
	code, parsed := p2Create(f, own, "second")
	if code != http.StatusForbidden || parsed["error"] != "insufficient_balance" || parsed["needed_micros"] != float64(2*cost) || parsed["left_micros"] != float64(2*cost-1) {
		t.Fatalf("the second: %d %v, want a refusal that counts both and tells the owner what is left", code, parsed)
	}
}

func TestWhoIsPaidForDoesNotLearnWhatTheOthersRun(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	first := p2AddSponsoredMember(f, "acc-one", "acc-boss", 2*cost-1)
	second := p2AddSponsoredMember(f, "acc-two", "acc-boss", 2*cost-1)
	if code, parsed := p2Create(f, first, "first"); code != http.StatusOK {
		t.Fatalf("the first: %d %v", code, parsed)
	}
	code, parsed := p2Create(f, second, "second")
	if code != http.StatusForbidden || parsed["error"] != "insufficient_balance" {
		t.Fatalf("the second: %d %v", code, parsed)
	}
	if parsed["needed_micros"] != float64(cost) || parsed["left_micros"] != nil {
		t.Fatalf("%v: want %d, what this sandbox needs for ten minutes, and nothing about the payer", parsed, cost)
	}
}
