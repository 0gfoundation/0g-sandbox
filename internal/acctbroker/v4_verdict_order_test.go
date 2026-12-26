package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type v4Accounts struct {
	mu        sync.Mutex
	answered  int
	passCalls int
	seen      []VerdictEntry
}

var errV4Busy = errors.New("no answer in this pass")

func (a *v4Accounts) resetPass() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.passCalls = 0
}

func (a *v4Accounts) LookupKey(context.Context, string) (Key, error) {
	return Key{}, errors.New("the key route is down")
}

func (a *v4Accounts) Verdict(context.Context, string, string, string) (Verdict, error) {
	return Verdict{}, errV4Busy
}

func (a *v4Accounts) Verdicts(ctx context.Context, e []VerdictEntry) ([]VerdictAnswer, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.passCalls++
	if a.passCalls > 3 {
		return nil, errV4Busy
	}
	out := make([]VerdictAnswer, len(e))
	for i, entry := range e {
		a.seen = append(a.seen, entry)
		out[i] = VerdictAnswer{Verdict: Verdict{AccountID: entry.AccountID, PrincipalID: entry.PrincipalID,
			KeyID: entry.KeyID, Serve: true, Cursor: 7,
			Scopes: []Scope{{Kind: "account", ID: entry.AccountID, LeftMicros: left(1 << 40)}}}}
	}
	a.answered += len(e)
	return out, nil
}

func (a *v4Accounts) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	out := []ItemOutcome{}
	for _, it := range items {
		out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	return out, nil, nil
}

func (a *v4Accounts) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *v4Accounts) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func TestV4TheOldestVerdictIsAskedForFirst(t *testing.T) {
	oldAtOnce := verdictCallsAtOnce
	verdictCallsAtOnce = 1
	t.Cleanup(func() { verdictCallsAtOnce = oldAtOnce })
	f := newUsageFixture(t)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	client := &v4Accounts{}
	f.br.Accounts = client
	base := wall.Now().Unix()
	tx, err := f.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	const payers = 1000
	const withVerdict = 300
	for i := range payers {
		id := fmt.Sprintf("%03d", i)
		if _, err := tx.Exec(`INSERT INTO orders(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,key_address,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
			VALUES (?,?,?,?,?,?,?,2,4,10,1000,2000,3000,'open',?,?,?)`,
			"v4-"+id, "prov-1", "sbx-"+id, "acc-"+id, "pr-"+id, "key-"+id, "0xk-"+id, base-7200, base-7200, base-7200); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := range withVerdict {
		id := fmt.Sprintf("%03d", i)
		if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
			AccountID: "acc-" + id, PrincipalID: "pr-" + id, KeyID: "key-" + id, Serve: true,
			Scopes: []Scope{{Kind: "account", ID: "acc-" + id, LeftMicros: left(1 << 40)}}, RefreshedAt: base - 600 + int64(i), WrittenAt: base - 600 + int64(i)}); err != nil {
			t.Fatal(err)
		}
		if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: "key-" + id, Usable: true,
			BegunAt: base - 10 - int64(withVerdict-1-i), WrittenAt: base - 10 - int64(withVerdict-1-i)}); err != nil {
			t.Fatal(err)
		}
	}
	for pass := 1; pass <= 4; pass++ {
		client.resetPass()
		if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
		wall.advance(time.Minute)
	}
	client.mu.Lock()
	seen := append([]VerdictEntry(nil), client.seen...)
	client.mu.Unlock()
	if len(seen) != payers {
		t.Fatalf("after four passes of three answered calls %d payers were asked, want all %d", len(seen), payers)
	}
	times := map[string]int{}
	firstVerdictAt := -1
	for i, e := range seen {
		times[e.AccountID+"/"+e.PrincipalID+"/"+e.KeyID]++
		if e.AccountID == "acc-000" && firstVerdictAt < 0 {
			firstVerdictAt = i
		}
	}
	for i := range payers {
		id := fmt.Sprintf("%03d", i)
		if times["acc-"+id+"/pr-"+id+"/key-"+id] != 1 {
			t.Fatalf("the payer %s was asked %d times in four passes, want once", id, times["acc-"+id+"/pr-"+id+"/key-"+id])
		}
	}
	for i := range withVerdict {
		id := fmt.Sprintf("%03d", i)
		where := -1
		for j, e := range seen {
			if e.AccountID == "acc-"+id {
				where = j
				break
			}
		}
		if i == 0 && where != payers-withVerdict {
			t.Fatalf("the oldest verdict is asked at place %d of %d, want the first place after the ones without a verdict", where, len(seen))
		}
		if i > 0 {
			prev := fmt.Sprintf("%03d", i-1)
			wherePrev := -1
			for j, e := range seen {
				if e.AccountID == "acc-"+prev {
					wherePrev = j
					break
				}
			}
			if where != wherePrev+1 {
				t.Fatalf("the verdict of acc-%s (older) is asked at %d and that of acc-%s (younger) at %d, want the oldest first", prev, wherePrev, id, where)
			}
		}
	}
	if firstVerdictAt < payers-withVerdict {
		t.Fatalf("a payer with a verdict was asked at place %d while %d payers had none", firstVerdictAt, payers-withVerdict)
	}
}
