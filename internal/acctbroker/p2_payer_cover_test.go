package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/ecdsa"
	"github.com/ethereum/go-ethereum/crypto"
)

type p2Member struct {
	priv    *ecdsa.PrivateKey
	addr    string
	account string
}

func p2Cost10(f *userFixture) int64 {
	rate := f.prov1.rate
	cost, ok := checkedPrecheckCost(2, 4, 10, &rate)
	if !ok {
		t := f.t
		t.Fatal("the fixture's snapshot cost does not compute")
	}
	return cost
}

func p2AddSponsoredMember(f *userFixture, account, payer string, payerLeft int64, scopes ...Scope) *p2Member {
	f.t.Helper()
	priv, err := crypto.GenerateKey()
	if err != nil {
		f.t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(priv.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: account, PrincipalID: "pr-" + account, KeyID: addr, Products: []string{"sandbox"}}
	v := Verdict{Serve: true, AccountID: account, PrincipalID: "pr-" + account, KeyID: addr, PayerID: payer,
		Scopes: append([]Scope{{Kind: "payer", ID: payer, LeftMicros: left(payerLeft)}}, scopes...)}
	f.accounts.verdicts[account+"/pr-"+account+"/"+addr] = v
	return &p2Member{priv: priv, addr: addr, account: account}
}

func p2Create(f *userFixture, m *p2Member, name string) (int, map[string]any) {
	f.t.Helper()
	body, _ := json.Marshal(map[string]any{"snapshot": "agentdna-base", "name": name})
	hdr := f.signUserReq(f.t, http.MethodPost, "/api/sandbox", body, m.priv)
	code, raw := f.call(f.t, http.MethodPost, "/api/sandbox", body, hdr)
	var parsed map[string]any
	json.Unmarshal(raw, &parsed)
	return code, parsed
}

func TestP2TenMembersOfOnePayerShareTheSameMoney(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	members := []*p2Member{}
	for i := 0; i < 10; i++ {
		members = append(members, p2AddSponsoredMember(f, fmt.Sprintf("acc-member-%02d", i), "acc-boss", cost))
	}
	passed := 0
	for i, m := range members {
		code, parsed := p2Create(f, m, fmt.Sprintf("box-%02d", i))
		if code == http.StatusOK {
			passed++
			continue
		}
		if code != http.StatusForbidden || parsed["error"] != "insufficient_balance" {
			t.Fatalf("member %d: code %d body %v", i, code, parsed)
		}
	}
	if passed != 1 {
		t.Fatalf("%d of the payer's ten members could order, want exactly 1", passed)
	}
}

func TestP2TwentyCreatesOfTenAccountsAtOnceShareTheSameMoney(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	members := []*p2Member{}
	for i := 0; i < 10; i++ {
		members = append(members, p2AddSponsoredMember(f, fmt.Sprintf("acc-member-%02d", i), "acc-boss", cost))
	}
	results := make([]int, 20)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m := members[i%len(members)]
			code, _ := p2Create(f, m, fmt.Sprintf("box-%02d", i))
			results[i] = code
		}(i)
	}
	wg.Wait()
	passed, refused, other := 0, 0, 0
	for _, code := range results {
		switch code {
		case http.StatusOK:
			passed++
		case http.StatusForbidden:
			refused++
		default:
			other++
		}
	}
	if other != 0 {
		t.Fatalf("answers besides 200 and 403: %d of 20", other)
	}
	if passed != 1 {
		t.Fatalf("%d of twenty creates went through on one payer's money, want exactly 1", passed)
	}
}

func TestP2ThePayersOwnOrdersCountForItsMembers(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	boss := p2AddSponsoredMember(f, "acc-boss", "acc-boss", 2*cost-1)
	member := p2AddSponsoredMember(f, "acc-member", "acc-boss", 2*cost-1)
	code, parsed := p2Create(f, boss, "boss-box")
	if code != http.StatusOK {
		t.Fatalf("the payer's own create: %d %v", code, parsed)
	}
	code, parsed = p2Create(f, member, "member-box")
	if code != http.StatusForbidden || parsed["error"] != "insufficient_balance" {
		t.Fatalf("a member of a payer that runs its own sandbox: %d %v", code, parsed)
	}
	if parsed["needed_micros"] != float64(2*cost) {
		t.Fatalf("the payer's own order did not count: needed %v, want %d", parsed["needed_micros"], 2*cost)
	}
}

func TestP2ASponsorshipCapCountsOnlyThatAccount(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	first := p2AddSponsoredMember(f, "acc-sponsored", "acc-boss", 10*cost, Scope{Kind: "sponsorship", ID: "acc-sponsored", LeftMicros: left(2*cost - 1)})
	other := p2AddSponsoredMember(f, "acc-other", "acc-boss", 10*cost)
	if code, parsed := p2Create(f, first, "cap-a"); code != http.StatusOK {
		t.Fatalf("first of the sponsored account: %d %v", code, parsed)
	}
	if code, parsed := p2Create(f, other, "other-a"); code != http.StatusOK {
		t.Fatalf("another sponsored account: %d %v", code, parsed)
	}
	code, parsed := p2Create(f, first, "cap-b")
	if code != http.StatusForbidden || parsed["error"] != "insufficient_balance" {
		t.Fatalf("the sponsorship cap: %d %v", code, parsed)
	}
	if parsed["needed_micros"] != float64(2*cost) {
		t.Fatalf("another account's orders counted against the sponsorship cap: needed %v", parsed["needed_micros"])
	}
}

func TestP2AKeyScopeCountsOnlyItsOwnOrders(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	member := p2AddSponsoredMember(f, "acc-sponsored", "acc-boss", 10*cost)
	memberScopes := f.accounts.verdicts["acc-sponsored/pr-acc-sponsored/"+member.addr]
	memberScopes.Scopes = append(memberScopes.Scopes, Scope{Kind: "key", ID: member.addr, LeftMicros: left(2*cost - 1)})
	f.accounts.verdicts["acc-sponsored/pr-acc-sponsored/"+member.addr] = memberScopes
	if code, parsed := p2Create(f, member, "first-of-key"); code != http.StatusOK {
		t.Fatalf("first of the capped key: %d %v", code, parsed)
	}
	code, parsed := p2Create(f, member, "second-of-key")
	if code != http.StatusForbidden || parsed["error"] != "insufficient_balance" {
		t.Fatalf("the capped key's second order: %d %v", code, parsed)
	}
	if parsed["needed_micros"] != float64(2*cost) {
		t.Fatalf("the key cap's needed = %v, want %d", parsed["needed_micros"], 2*cost)
	}
}

func TestP2AnOrderAtRestDoesNotCountForThePayer(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	member := p2AddSponsoredMember(f, "acc-sponsored", "acc-boss", 2*cost-1)
	code, parsed := p2Create(f, member, "runs-a-while")
	if code != http.StatusOK {
		t.Fatalf("first of the sponsored account: %d %v", code, parsed)
	}
	now := f.br.Now().Unix()
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-sponsored", OrderOpen)
	if err != nil || len(orders) != 1 {
		t.Fatalf("open orders of the sponsored account: %v %v", orders, err)
	}
	nth, err := f.store.AskStop(context.Background(), orders[0].ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.ConfirmStop(context.Background(), orders[0].ID, nth, now); err != nil {
		t.Fatal(err)
	}
	code2, parsed2 := p2Create(f, member, "after-the-stop")
	if code2 != http.StatusOK {
		t.Fatalf("an order at rest must not count: %d %v", code2, parsed2)
	}
}

type p2PayerReader interface {
	ListOrdersOfPayer(ctx context.Context, payerID string) ([]Order, error)
	NewestOrderWindowsOfPayer(ctx context.Context, payerID string) (map[OrderWindowKey]OrderWindow, error)
}

func p2PayerStore(t *testing.T) (*SQLiteStore, p2PayerReader, *userFixture) {
	t.Helper()
	f := newUserFixture(t)
	reader, ok := any(f.store).(p2PayerReader)
	if !ok {
		f.t.Fatal("the store cannot read the orders of a payer with one query and their newest minutes with one")
	}
	tx, err := f.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for acct := 1; acct <= 49; acct++ {
		if _, err := tx.Exec(`INSERT INTO triple_verdicts(account_id,principal_id,key_id,serve,reason,payer_id,refreshed_at)
			VALUES (?,'pr-x','k-x',1,'','',1800000000)`, fmt.Sprintf("acc-member-%02d", acct)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO triple_verdicts(account_id,principal_id,key_id,serve,reason,payer_id,refreshed_at)
		VALUES ('acc-boss','pr-x','k-x',1,'','',1800000000)`); err != nil {
		t.Fatal(err)
	}
	for acct := 1; acct <= 50; acct++ {
		acc, payer := "acc-boss", ""
		if acct > 1 {
			acc, payer = fmt.Sprintf("acc-member-%02d", acct-1), "acc-boss"
		}
		if _, err := tx.Exec(`UPDATE triple_verdicts SET payer_id=? WHERE account_id=?`, payer, acc); err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 10; j++ {
			order := fmt.Sprintf("ord-%02d-%02d", acct, j)
			if _, err := tx.Exec(`INSERT INTO orders(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,
				cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
				VALUES (?,'prov-1',?,?,'pr-x','k-x',2,4,10,100,100,100,'open',1800000000,1800000000,1800000000)`,
				order, "sbx-"+order, acc); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(`INSERT INTO usage_windows(provider_app_id,sandbox_id,window_start,item_json,answer_json,received_at,run_secs)
				VALUES ('prov-1',?,1800000500,'[]','[]',1800000600,60)`, "sbx-"+order); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return f.store, reader, f
}

func TestP2ThePayersOrdersComeWithTwoQueriesOverHoweverManyAccounts(t *testing.T) {
	store, reader, _ := p2PayerStore(t)
	ctx := context.Background()
	store.QueryCountReset()
	orders, err := reader.ListOrdersOfPayer(ctx, "acc-boss")
	if err != nil || len(orders) != 500 {
		t.Fatalf("orders of the payer: %d %v, want 500", len(orders), err)
	}
	windows, err := reader.NewestOrderWindowsOfPayer(ctx, "acc-boss")
	if err != nil || len(windows) != 500 {
		t.Fatalf("windows of the payer: %d %v, want 500", len(windows), err)
	}
	if n := store.QueryCount(); n != 2 {
		t.Fatalf("the payer's 50 accounts were read with %d queries, want 2", n)
	}
}

func TestP2ThePayersCheckStaysIndexedAndFastWithACrowdOfOrders(t *testing.T) {
	store, reader, _ := p2PayerStore(t)
	ctx := context.Background()
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS p2_tmp (x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO orders(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,
		cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at)
		VALUES (?,'prov-x',?,'acc-closed','pr-x','k-x',2,4,10,100,100,100,'closed',1800000000,1800000000,1800000000,1800000100)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100000; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("old-%06d", i), "oldsbx-"+fmt.Sprintf("%06d", i)); err != nil {
			t.Fatal(err)
		}
	}
	tx.Commit()
	if reader != nil {
	}
	for _, q := range []string{
		`SELECT id FROM orders o WHERE o.state IN (?, ?) AND (
			EXISTS (SELECT 1 FROM triple_verdicts t WHERE t.account_id=o.account_id AND t.principal_id=o.principal_id AND t.key_id=o.key_id AND t.payer_id=?)
			OR (o.account_id=? AND NOT EXISTS (SELECT 1 FROM triple_verdicts t WHERE t.account_id=o.account_id AND t.principal_id=o.principal_id AND t.key_id=o.key_id AND t.payer_id!='')))`,
	} {
		rows, err := store.db.Query("EXPLAIN QUERY PLAN "+q, string(OrderPlacing), string(OrderOpen), "acc-boss", "acc-boss")
		if err != nil {
			t.Fatal(err)
		}
		scan := false
		for rows.Next() {
			var zig, zag, detail string
			var n int64
			if err := rows.Scan(&zig, &n, &zag, &detail); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(detail, "SCAN TABLE") {
				scan = true
			}
		}
		rows.Close()
		if scan {
			t.Fatalf("the payer's orders are read without an index: %s", q[:60])
		}
	}
	begin := time.Now()
	_, err = reader.ListOrdersOfPayer(ctx, "acc-boss")
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.NewestOrderWindowsOfPayer(ctx, "acc-boss")
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(begin); took > 50*time.Millisecond {
		t.Fatalf("the payer's check took %s over 500 open and 100000 closed orders, want under 50 ms", took)
	}
}

func TestP2APrincipalScopeCountsOnlyItsOwnOrders(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := p2Cost10(f)
	member := p2AddSponsoredMember(f, "acc-sponsored", "acc-boss", 10*cost)
	memberScopes := f.accounts.verdicts["acc-sponsored/pr-acc-sponsored/"+member.addr]
	memberScopes.Scopes = append(memberScopes.Scopes, Scope{Kind: "principal", ID: "pr-acc-sponsored", LeftMicros: left(2*cost - 1)})
	f.accounts.verdicts["acc-sponsored/pr-acc-sponsored/"+member.addr] = memberScopes
	if code, parsed := p2Create(f, member, "first-of-principal"); code != http.StatusOK {
		t.Fatalf("first of the capped principal: %d %v", code, parsed)
	}
	code, parsed := p2Create(f, member, "second-of-principal")
	if code != http.StatusForbidden || parsed["error"] != "insufficient_balance" {
		t.Fatalf("the capped principal's second order: %d %v", code, parsed)
	}
	if parsed["needed_micros"] != float64(2*cost) {
		t.Fatalf("the principal cap's needed = %v, want %d", parsed["needed_micros"], 2*cost)
	}
}
