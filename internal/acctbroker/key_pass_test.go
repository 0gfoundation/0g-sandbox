package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type n4Client struct {
	n2Client
	mu        sync.Mutex
	seen      []string
	hang      map[string]bool
	hangWait  time.Duration
	reportsOn bool
}

func (c *n4Client) LookupKey(ctx context.Context, address string) (Key, error) {
	if c.hangWait > 0 && c.hang[address] {
		select {
		case <-time.After(c.hangWait):
		case <-ctx.Done():
			c.mu.Lock()
			c.seen = append(c.seen, address)
			c.mu.Unlock()
			return Key{}, ctx.Err()
		}
	}
	k, err := c.n2Client.LookupKey(ctx, address)
	c.mu.Lock()
	c.seen = append(c.seen, address)
	c.mu.Unlock()
	return k, err
}

func (c *n4Client) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return Verdict{AccountID: accountID, PrincipalID: principalID, KeyID: keyID, PayerID: accountID, Serve: true, Cursor: 100}, nil
}

func (c *n4Client) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []ItemOutcome
	var vs []Verdict
	seen := map[string]bool{}
	for _, it := range items {
		out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
		if !seen[it.KeyID] {
			seen[it.KeyID] = true
			vs = append(vs, Verdict{AccountID: it.AccountID, PrincipalID: it.PrincipalID, KeyID: it.KeyID,
				PayerID: it.AccountID, Serve: true, Cursor: 100})
		}
	}
	return out, vs, nil
}

func n4Seen(t *testing.T, c *n4Client, address string) bool {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range c.seen {
		if a == address {
			return true
		}
	}
	return false
}

func n4FirstSeen(t *testing.T, c *n4Client) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.seen) == 0 {
		return ""
	}
	return c.seen[0]
}

func n4ReportMinute(t *testing.T, br *Broker, n int, ws int64) {
	t.Helper()
	items := make([]map[string]any, 0, n)
	for i := range n {
		id := fmt.Sprintf("%02d", i)
		items = append(items, map[string]any{"sandbox_id": "sbx-" + id, "order_id": "ord-" + id,
			"account_id": "acc-" + id, "cpu": 2, "mem_gb": 4, "disk_gb": 10, "run_secs": 60, "present": true, "closed": false})
	}
	raw, _ := json.Marshal(map[string]any{"window_start": ws, "window_end": ws + 60, "items": items})
	code, body, _, _, err := br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil || code != 200 {
		t.Fatalf("usage: %d %.200s %v", code, body, err)
	}
	if err := br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
}

func n4SeedAll(t *testing.T, f *usageFixture, n int, verdictAt, keyAt int64) {
	t.Helper()
	if _, err := f.store.db.Exec(`DELETE FROM orders`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`DELETE FROM triple_verdicts`); err != nil {
		t.Fatal(err)
	}
	tx, err := f.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		id := fmt.Sprintf("%02d", i)
		if _, err := tx.Exec(`INSERT INTO orders(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,key_address,
			cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
			VALUES (?,?,?,?,?,?,?,2,4,10,100,100,100,'open',1800000000,1800000000,1800000000)`,
			"ord-"+id, "prov-1", "sbx-"+id, "acc-"+id, "pr-"+id, "key-"+id, "0x"+id); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO triple_verdicts(account_id,principal_id,key_id,serve,reason,payer_id,scopes,refreshed_at,written_at,cursor)
			VALUES (?,?,?,1,'','', '[]',?,?,100)`, "acc-"+id, "pr-"+id, "key-"+id, verdictAt, verdictAt); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO key_states(key_id,usable,expires_at,refreshed_at,written_at,cursor,marked_at)
			VALUES (?,1,0,?,?,100,0)`, "key-"+id, keyAt, keyAt); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestN4AfterSixMinutesEveryKeyWasLookedUp(t *testing.T) {
	f := newUsageFixture(t)
	base := time.Unix(1800000600, 0)
	clock := &clockBox{t: base}
	f.br.Now = clock.Now
	c := &n4Client{n2Client: n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}}}
	f.br.Accounts = c
	n4SeedAll(t, f, 60, base.Unix()-30, base.Unix()-30)
	for m := range 7 {
		clock.mu.Lock()
		clock.t = base.Add(time.Duration(m) * time.Minute)
		clock.mu.Unlock()
		n4ReportMinute(t, f.br, 60, base.Unix()+int64(m-1)*60)
		if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	never := []string{}
	for i := range 60 {
		if !n4Seen(t, c, fmt.Sprintf("0x%02d", i)) {
			never = append(never, fmt.Sprintf("%02d", i))
		}
	}
	if len(never) > 0 {
		t.Fatalf("after six minutes %d keys were never looked up, want every one of the sixty: %v", len(never), never)
	}
}

func TestN4UnknownWalletsDoNotTakeThePassesPlaces(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	base := time.Unix(1800000600, 0)
	clock := &clockBox{t: base}
	c := &n4Client{n2Client: n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}}}
	const n = 40
	for i := range n {
		id := fmt.Sprintf("%02d", i)
		n2Seed(t, store, "ord-"+id, "sbx-"+id, "acc-"+id, "pr-"+id, "key-"+id, "0x"+id)
		if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-" + id, PrincipalID: "pr-" + id,
			KeyID: "key-" + id, Serve: true, RefreshedAt: base.Unix() - 600, WrittenAt: base.Unix() - 600}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetKeyState(context.Background(), KeyState{KeyID: "key-" + id, Usable: true,
			BegunAt: base.Unix() - 600, WrittenAt: base.Unix() - 600, Cursor: 100}); err != nil {
			t.Fatal(err)
		}
		if i%5 == 0 {
			c.fail["0x"+id] = true
		}
	}
	br := n2Broker(store, c, clock)
	for m := range 40 {
		clock.mu.Lock()
		clock.t = base.Add(time.Duration(m) * time.Minute)
		clock.mu.Unlock()
		if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
		if m%10 != 0 && m != 39 {
			continue
		}
		now := clock.Now().Unix()
		var staleKeys, staleVerdicts []string
		for i := range n {
			if i%5 == 0 {
				continue
			}
			id := fmt.Sprintf("%02d", i)
			var keyAt, verdictAt int64
			if err := store.db.QueryRow(`SELECT refreshed_at FROM key_states WHERE key_id=?`, "key-"+id).Scan(&keyAt); err != nil {
				t.Fatal(err)
			}
			if err := store.db.QueryRow(`SELECT refreshed_at FROM triple_verdicts WHERE key_id=?`, "key-"+id).Scan(&verdictAt); err != nil {
				t.Fatal(err)
			}
			if now-keyAt > 360 {
				staleKeys = append(staleKeys, id)
			}
			if now-verdictAt > 360 {
				staleVerdicts = append(staleVerdicts, id)
			}
		}
		if len(staleKeys)+len(staleVerdicts) > 0 {
			t.Fatalf("minute %d: %d known keys and %d verdicts older than six minutes (keys %v verdicts %v)",
				m, len(staleKeys), len(staleVerdicts), staleKeys[:min(5, len(staleKeys))], staleVerdicts[:min(5, len(staleVerdicts))])
		}
	}
}

func TestN4AHundredHangingLookupsDoNotStopThePass(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	base := time.Unix(1800000600, 0)
	clock := &clockBox{t: base}
	c := &n4Client{n2Client: n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}},
		hang: map[string]bool{}, hangWait: 100 * time.Millisecond}
	const n = 300
	for i := range n {
		id := fmt.Sprintf("%03d", i)
		n2Seed(t, store, "ord-"+id, "sbx-"+id, "acc-"+id, "pr-"+id, "key-"+id, "0x"+id)
		if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-" + id, PrincipalID: "pr-" + id,
			KeyID: "key-" + id, Serve: true, RefreshedAt: base.Unix() - 600, WrittenAt: base.Unix() - 600}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetKeyState(context.Background(), KeyState{KeyID: "key-" + id, Usable: true,
			BegunAt: base.Unix() - 600, WrittenAt: base.Unix() - 600, Cursor: 100}); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			c.hang["0x"+id] = true
		}
	}
	markedID := "299"
	if _, err := store.db.Exec(`UPDATE key_states SET marked_at=? WHERE key_id=?`, base.Unix()-60, "key-"+markedID); err != nil {
		t.Fatal(err)
	}
	br := n2Broker(store, c, clock)
	markedAtPass := 0
	lastLate := ""
	for m := range 11 {
		clock.mu.Lock()
		clock.t = base.Add(time.Duration(m) * time.Minute)
		clock.mu.Unlock()
		if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
		if markedAtPass == 0 && n4Seen(t, c, "0x"+markedID) {
			markedAtPass = m
		}
	}
	if markedAtPass == 0 || markedAtPass > 2 {
		t.Fatalf("a marked healthy payer was looked up at minute %d, want within two", markedAtPass)
	}
	for i := range n {
		id := fmt.Sprintf("%03d", i)
		if c.hang["0x"+id] {
			continue
		}
		var keyAt int64
		if err := store.db.QueryRow(`SELECT refreshed_at FROM key_states WHERE key_id=?`, "key-"+id).Scan(&keyAt); err != nil {
			t.Fatal(err)
		}
		if clock.Now().Unix()-keyAt > 600 {
			lastLate = id
		}
	}
	if lastLate != "" {
		t.Fatalf("payer %s was not looked up within ten minutes although it answers at once", lastLate)
	}
}

func TestN4AClosedOrderIsNotAskedAgainAndTheMapsAreEmpty(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	base := time.Unix(1800000600, 0)
	clock := &clockBox{t: base}
	c := &n4Client{n2Client: n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}}}
	n2Seed(t, store, "ord-a", "sbx-a", "acc-a", "pr-a", "key-a", "0xa")
	n2Seed(t, store, "ord-b", "sbx-b", "acc-b", "pr-b", "key-b", "0xb")
	c.n2Client.fail["0xa"] = true
	br := n2Broker(store, c, clock)
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE orders SET state='closed', closed_at=? WHERE id='ord-a'`, base.Unix()); err != nil {
		t.Fatal(err)
	}
	c.n2Client.fail["0xa"] = false
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	br.refreshBackoff.mu.Lock()
	next, last := len(br.refreshBackoff.next), len(br.refreshBackoff.last)
	br.refreshBackoff.mu.Unlock()
	if next+last != 0 {
		t.Fatalf("the back-off still holds %d next-try and %d wait entries of payers that are gone", next, last)
	}
	n := 0
	c.mu.Lock()
	n = len(c.seen)
	c.mu.Unlock()
	if n != 2 {
		t.Fatalf("the closed order's payer was asked again: %d lookups in two passes, want 2", n)
	}
}

func TestN4ThePayersQueryUsesAnIndexAndJoinsTheKeys(t *testing.T) {
	f := newUsageFixture(t)
	tx, err := f.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 100000 {
		if _, err := tx.Exec(`INSERT INTO orders(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,
			cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
			VALUES (?,?,?,?,?,?,2,4,10,100,100,100,'closed',1700000000,1700000000,1700000000)`,
			fmt.Sprintf("c%06d", i), "prov-1", fmt.Sprintf("cs%06d", i), "acc", "pr", "k"); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 200 {
		if _, err := tx.Exec(`INSERT INTO orders(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,key_address,cpu,mem_gb,disk_gb,
			cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
			VALUES (?,?,?,?,?,?,?,2,4,10,100,100,100,'open',1700000000,1700000000,1700000000)`,
			fmt.Sprintf("o%03d", i), "prov-1", fmt.Sprintf("os%03d", i), "acco", "pro", "ko", "0xk"); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	plan := p2Plan(t, f, openOrderPayersQuery, string(OrderPlacing), string(OrderOpen))
	joined := ""
	for _, line := range plan {
		joined += line + "\n"
	}
	if !strings.Contains(joined, "key_states") {
		t.Fatalf("the payers query does not read the keys' own time:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN orders") {
		t.Fatalf("the payers query scans the orders table:\n%s", joined)
	}
	if !strings.Contains(joined, "orders_open_payers") {
		t.Fatalf("the payers query does not use the open-order index:\n%s", joined)
	}
}

func TestN4ThePassReadsThePayerWhoseKeyIsTheOldest(t *testing.T) {
	f := newUsageFixture(t)
	base := time.Unix(1800000600, 0)
	clock := &clockBox{t: base}
	f.br.Now = clock.Now
	c := &n4Client{n2Client: n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}}}
	f.br.Accounts = c
	if _, err := f.store.db.Exec(`DELETE FROM orders`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`DELETE FROM triple_verdicts`); err != nil {
		t.Fatal(err)
	}
	n2Seed(t, f.store, "ord-fresh-key", "sbx-f", "acc-f", "pr-f", "key-f", "0xf")
	n2Seed(t, f.store, "ord-old-key", "sbx-o", "acc-o", "pr-o", "key-o", "0xo")
	for _, s := range []struct {
		acc, key    string
		verdict, ks int64
	}{
		{"acc-f", "key-f", base.Unix() - 1800, base.Unix()},
		{"acc-o", "key-o", base.Unix(), base.Unix() - 1800},
	} {
		if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: s.acc, PrincipalID: "pr-" + s.acc[4:],
			KeyID: s.key, Serve: true, RefreshedAt: s.verdict, WrittenAt: s.verdict}); err != nil {
			t.Fatal(err)
		}
		if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: s.key, Usable: true,
			BegunAt: s.ks, WrittenAt: s.ks, Cursor: 100}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n4Seen(t, c, "0xf") {
		t.Fatal("the pass read the payer whose key was looked up a moment ago before one that was never read")
	}
	if !n4Seen(t, c, "0xo") {
		t.Fatal("the pass did not read the payer whose key was looked up longest ago")
	}
	_ = n4FirstSeen
}

func TestN4APlacingOrderIsReadByThePass(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	base := time.Unix(1800000600, 0)
	clock := &clockBox{t: base}
	c := &n4Client{n2Client: n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}}}
	n2Seed(t, store, "ord-placing", "sbx-p", "acc-p", "pr-p", "key-p", "0xp")
	if _, err := store.db.Exec(`UPDATE orders SET state='placing', opened_at=0 WHERE id='ord-placing'`); err != nil {
		t.Fatal(err)
	}
	if err := store.SetKeyState(context.Background(), KeyState{KeyID: "key-p", Usable: true,
		BegunAt: base.Unix() - 600, WrittenAt: base.Unix() - 600, Cursor: 100}); err != nil {
		t.Fatal(err)
	}
	br := n2Broker(store, c, clock)
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !n4Seen(t, c, "0xp") {
		t.Fatal("the pass did not read the payer of an order that is still placing")
	}
}
