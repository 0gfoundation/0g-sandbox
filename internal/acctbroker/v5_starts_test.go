package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

type v5StartKey struct {
	priv    *ecdsa.PrivateKey
	addr    string
	account string
}

type v5StartAccounts struct {
	mu        sync.Mutex
	keys      map[string]Key
	verdicts  map[string]Verdict
	holdBoth  chan struct{}
	arrived   int
	holdOnce  sync.Once
	waitBoth  bool
	verdictMu sync.Mutex
}

func (a *v5StartAccounts) LookupKey(_ context.Context, address string) (Key, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k, ok := a.keys[address]
	if !ok {
		return Key{}, ErrKeyUnknown
	}
	return k, nil
}

func (a *v5StartAccounts) Verdict(_ context.Context, acc, pr, key string) (Verdict, error) {
	a.verdictMu.Lock()
	a.arrived++
	if a.waitBoth && a.arrived == 2 {
		a.holdOnce.Do(func() { close(a.holdBoth) })
	}
	a.verdictMu.Unlock()
	if a.waitBoth {
		<-a.holdBoth
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.verdicts[acc+"/"+pr+"/"+key], nil
}

func (a *v5StartAccounts) Verdicts(ctx context.Context, e []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, e)
}

func (a *v5StartAccounts) ReportUsage(_ context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	out := []ItemOutcome{}
	for _, it := range items {
		out = append(out, ItemOutcome{EventID: it.EventID, Outcome: "applied"})
	}
	return out, nil, nil
}

func (a *v5StartAccounts) Feed(context.Context, string) ([]AccountEvent, string, error) {
	return nil, "", nil
}

func (a *v5StartAccounts) ReclaimCheck(context.Context, string) (bool, error) { return false, nil }

func v5AddStartKey(f *userFixture, accounts *v5StartAccounts, account, payer string, payerLeft int64, serve bool) *v5StartKey {
	f.t.Helper()
	priv, err := crypto.GenerateKey()
	if err != nil {
		f.t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(priv.PublicKey).Hex())
	accounts.mu.Lock()
	accounts.keys[addr] = Key{AccountID: account, PrincipalID: "pr-" + account, KeyID: "key-" + account, Products: []string{"sandbox"}, Role: "owner"}
	accounts.verdicts[account+"/pr-"+account+"/key-"+account] = Verdict{
		AccountID: account, PrincipalID: "pr-" + account, KeyID: "key-" + account, Serve: serve,
		PayerID: payer, Scopes: []Scope{{Kind: "payer", ID: payer, LeftMicros: left(payerLeft)}}, Cursor: 5}
	accounts.mu.Unlock()
	return &v5StartKey{priv: priv, addr: addr, account: account}
}

func v5AtRestOrder(t *testing.T, f *userFixture, id, account string) {
	t.Helper()
	o := openOrder(id, "prov-1", "sbx-"+id, account, "pr-"+account, "key-"+account)
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: account, PrincipalID: "pr-" + account, KeyID: "key-" + account, Serve: true, PayerID: "acc-spon",
		Scopes: []Scope{{Kind: "payer", ID: "acc-spon", LeftMicros: left(1 << 40)}}, RefreshedAt: f.br.Now().Unix() - 60}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,received_at,run_secs)
		VALUES ('prov-1',?,?,?,?,?,?,0)`, "sbx-"+id, o.CreatedAt+60, "{}", "{}", "[]", o.CreatedAt+60); err != nil {
		t.Fatal(err)
	}
}

func TestV5TheSecondStartOfASponsoredAccountCountsTheFirst(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	accounts := &v5StartAccounts{keys: map[string]Key{}, verdicts: map[string]Verdict{}, holdBoth: make(chan struct{}), waitBoth: true}
	f.br.Accounts = accounts
	cost := checkedPrecheckCostOf(f)
	left := cost + cost/2
	kA := v5AddStartKey(f, accounts, "acc-a", "acc-spon", left, true)
	kB := v5AddStartKey(f, accounts, "acc-b", "acc-spon", left, true)
	v5AtRestOrder(t, f, "ord-a", "acc-a")
	v5AtRestOrder(t, f, "ord-b", "acc-b")
	// Whoever is about to store its start waits for the other one, which comes this far only when no lock keeps it back.
	var stored atomic.Int64
	both := make(chan struct{})
	f.br.Store = &l3Store{SQLiteStore: f.store, onStartOrder: func(string) {
		if stored.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(300 * time.Millisecond):
		}
	}}
	type result struct {
		code int
		body []byte
	}
	out := make(chan result, 2)
	start := func(k *v5StartKey, id string) {
		path := "/api/sandbox/sbx-" + id + "/start"
		hdr := f.signUserReq(t, http.MethodPost, path, nil, k.priv)
		code, body := f.call(t, http.MethodPost, path, nil, hdr)
		out <- result{code, body}
	}
	go start(kA, "ord-a")
	go start(kB, "ord-b")
	first := <-out
	second := <-out
	for _, r := range []result{first, second} {
		if r.code == http.StatusOK {
			continue
		}
		if r.code != http.StatusForbidden || !strings.Contains(string(r.body), "insufficient_balance") {
			t.Fatalf("a start of two accounts of one sponsor: %d %s", r.code, r.body)
		}
		var parsed map[string]any
		json.Unmarshal(r.body, &parsed)
		if parsed["needed_micros"] != float64(cost) {
			t.Fatalf("the refused start names %v as its own need, want %d: the rest of the sum is what the other account runs on the sponsor", parsed["needed_micros"], cost)
		}
		if _, has := parsed["left_micros"]; has {
			t.Fatalf("a member of a sponsored account is told the payer's remainder: %s", r.body)
		}
	}
	if first.code == second.code {
		t.Fatalf("both starts were answered %d, want the payer's lock to let one pass and refuse the other", first.code)
	}
}

func TestV5AStartRefusedByTheVerdictStillStoresIt(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	accounts := &v5StartAccounts{keys: map[string]Key{}, verdicts: map[string]Verdict{}}
	f.br.Accounts = accounts
	k := v5AddStartKey(f, accounts, "acc-ref", "acc-spon", 1<<40, false)
	accounts.mu.Lock()
	v := accounts.verdicts["acc-ref/pr-acc-ref/key-acc-ref"]
	v.Reason = "no_funds"
	accounts.verdicts["acc-ref/pr-acc-ref/key-acc-ref"] = v
	accounts.mu.Unlock()
	v5AtRestOrder(t, f, "ord-ref", "acc-ref")
	path := "/api/sandbox/sbx-ord-ref/start"
	hdr := f.signUserReq(t, http.MethodPost, path, nil, k.priv)
	code, body := f.call(t, http.MethodPost, path, nil, hdr)
	if code != http.StatusForbidden || !strings.Contains(string(body), "verdict") {
		t.Fatalf("the start of a stopped payer: %d %s", code, body)
	}
	tvs, err := f.store.TripleVerdicts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tv := range tvs {
		if tv.AccountID == "acc-ref" && tv.PrincipalID == "pr-acc-ref" && tv.KeyID == "key-acc-ref" {
			found = true
			if tv.Serve || tv.Reason != "no_funds" {
				t.Fatalf("the stored verdict of the refused start: %+v, want stop no_funds", tv)
			}
		}
	}
	if !found {
		t.Fatal("the verdict that the refused start read was not stored")
	}
}

func checkedPrecheckCostOf(f *userFixture) int64 {
	rate := openOrder("cost", "prov-1", "sbx-cost", "acc-cost", "pr-cost", "key-cost").Rate
	cost, ok := checkedPrecheckCost(2, 4, 10, &rate)
	if !ok {
		f.t.Fatal("the order's ten-minute cost does not compute")
	}
	return cost
}
