package acctbroker

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"net/http"
	"sync/atomic"
)

func TestB9ACreateWhoseConnectionClosesSettlesAsUnanswered(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	setLimit(t, &createCallLimit, 25*time.Second)
	ctx := context.Background()
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		return 0, nil, fmt.Errorf("%w: connection closed", ErrRequestUnanswered)
	}
	f.br.ProviderGateway = gw
	key, _ := f.accounts.LookupKey(ctx, f.addr)
	uc := &userContext{address: f.addr, key: key, arrived: f.br.Now()}
	body := createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" })
	resp, code := f.br.handleCreate(ctx, uc, body)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("a hung-up create must end unanswered: %d %s", code, resp)
	}
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	if parsed["error"] != "create_unanswered" {
		t.Fatalf("body: %s", resp)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderPlacing || orders[0].SandboxID != "" {
		t.Fatalf("the hung-up order must stay placing with its forward: %+v", orders)
	}
	forwards, _ := f.store.ListPlacingForwards(context.Background())
	if len(forwards) != 1 {
		t.Fatalf("the hung-up create lost its forward: %+v", forwards)
	}
	var claims int64
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM order_work_claims`).Scan(&claims); err != nil {
		t.Fatal(err)
	}
	if claims != 0 {
		t.Fatalf("claims left behind: %d", claims)
	}
}

func (a *d10Alerter) ofKind(kind alert.Kind) []alert.Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []alert.Entry{}
	for _, e := range a.alerts {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func TestD10CreateAnswerNamingAHeldSandboxIDIsRefused(t *testing.T) {
	sbx := "sbx-held"
	for _, tc := range []struct {
		heldState OrderState
		heldAt    string
		createAt  string
		deletes   int64
		keepsID   bool
	}{
		{heldState: OrderOpen, heldAt: "prov-1", createAt: "prov-2", deletes: 1, keepsID: true},
		{heldState: OrderClosed, heldAt: "prov-1", createAt: "prov-2", deletes: 1, keepsID: true},
		{heldState: OrderAbandoned, heldAt: "prov-1", createAt: "prov-2", deletes: 1, keepsID: true},
		{heldState: OrderClosed, heldAt: "prov-2", createAt: "prov-2", deletes: 1, keepsID: false},
		{heldState: OrderAbandoned, heldAt: "prov-2", createAt: "prov-2", deletes: 1, keepsID: false},
		{heldState: OrderOpen, heldAt: "prov-2", createAt: "prov-2", deletes: 0, keepsID: false},
	} {
		f := newUserFixture(t)
		f.addListings()
		f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
		creating := llProv(t, f, tc.createAt)
		creating.forcedID.Store(sbx)
		heldID := d10HeldOrder(t, f, "ord-held", tc.heldAt, sbx, tc.heldState)
		rec := &d10Alerter{}
		f.br.SetAlerter(rec)
		code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
			b["provider_app_id"] = tc.createAt
		}), nil)
		if code != http.StatusBadGateway {
			t.Fatalf("%s at %s, create at %s: code %d body %s, want 502", tc.heldState, tc.heldAt, tc.createAt, code, body)
		}
		var parsed map[string]any
		json.Unmarshal(body, &parsed)
		if parsed["error"] != "create_failed" {
			t.Fatalf("error = %v, want create_failed", parsed["error"])
		}
		if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := creating.deletes.Load(); got != tc.deletes {
			t.Fatalf("%s at %s: deletes to the answering provider = %d, want %d", tc.heldState, tc.heldAt, got, tc.deletes)
		}
		if all := f.prov1.deletes.Load() + f.prov2.deletes.Load(); all != tc.deletes {
			t.Fatalf("%s at %s: %d deletes at all providers, want %d", tc.heldState, tc.heldAt, all, tc.deletes)
		}
		alerts := rec.ofKind(alert.KindSandboxIdReused)
		if len(alerts) != 1 {
			t.Fatalf("%s at %s: %d sandbox_id_reused alerts, want 1", tc.heldState, tc.heldAt, len(alerts))
		}
		if alerts[0].Details["held_order"] != heldID || alerts[0].Details["sandbox"] != sbx {
			t.Fatalf("alert details = %v, want both orders named", alerts[0].Details)
		}
		held, err := f.store.GetOrder(context.Background(), heldID)
		if err != nil {
			t.Fatal(err)
		}
		if held.State != tc.heldState || held.SandboxID != sbx {
			t.Fatalf("held order changed: %+v", held)
		}
		orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range orders {
			if o.ID == heldID {
				continue
			}
			if o.State != OrderAbandoned {
				t.Fatalf("the create's order is %s, want abandoned", o.State)
			}
			if (o.SandboxID == sbx) != tc.keepsID {
				t.Fatalf("the refused create's order keeps the sandbox id %q: %v, want %v", o.SandboxID, o.SandboxID == sbx, tc.keepsID)
			}
		}
	}
}

type d10Alerter struct {
	mu     sync.Mutex
	alerts []alert.Entry
}

func TestSandboxIDCreateAnswerWithAnythingButAPlainShortIDIsRefused(t *testing.T) {
	bad := map[string]string{
		"40KB":               strings.Repeat("a", 40<<10),
		"non-ASCII":          strings.Repeat("é", 6<<10),
		"dot-dot-slash":      "../x",
		"slash":              "a/b",
		"question":           "a?b",
		"leading-dot":        ".a",
		"leading-dash":       "-a",
		"leading-underscore": "_a",
		"129 chars":          strings.Repeat("a", 129),
		"empty":              "",
	}
	for name, id := range bad {
		t.Run(name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			gw := d20GatewayWithID(id)
			f.br.ProviderGateway = gw
			rec := &d10Alerter{}
			f.br.SetAlerter(rec)
			code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" }), nil)
			if code != http.StatusBadGateway || !strings.Contains(string(body), "create_failed") {
				t.Fatalf("create with id %q: %d %s, want 502 create_failed", id[:min(len(id), 16)], code, body)
			}
			orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
			if err != nil {
				t.Fatal(err)
			}
			if len(orders) != 1 || orders[0].State != OrderPlacing {
				t.Fatalf("orders after the refusal: %+v, want one placing order for the reaper", orders)
			}
			if n := len(rec.ofKind(alert.Kind("invalid_sandbox_id"))); n != 1 {
				t.Fatalf("alerts of the new kind: %d, want 1", n)
			}
			if got := gw.deletesTo("prov-1"); got != 0 {
				t.Fatalf("deletes sent: %d, want 0", got)
			}
			rows, _ := f.store.DueProviderDeletes(context.Background(), farFuture)
			if len(rows) != 0 {
				t.Fatalf("queued deletes: %+v, want none", rows)
			}
		})
	}
}

func TestSandboxIDACreateAnswerWith128PlainCharactersIsAccepted(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = d20GatewayWithID(strings.Repeat("a", 128))
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" }), nil)
	if code != http.StatusOK {
		t.Fatalf("create with a 128-char id: %d %s", code, body)
	}
	if d23OpenOrder(t, f.store, "ord-"+strconv.FormatInt(orderSeq.Load(), 10)).State != OrderOpen {
		t.Fatal("the order did not open")
	}
}

func (f *userFixture) n1SetServeLeft(micros int64) {
	f.t.Helper()
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(micros)}}}
}

func TestN1AnAbandonedOrderOfA503DoesNotCount(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	prov2Cost := n1Cost10(t, f.prov2.rate)
	f.n1SetServeLeft(prov2Cost + 10)
	f.prov1.failMode = "503"
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create that moves to the second provider: %d %s", code, body)
	}
	var resp map[string]any
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatal(err)
	}
	if resp["provider_app_id"] != "prov-2" {
		t.Fatalf("provider = %v body %s", resp["provider_app_id"], body)
	}
	if f.prov1.creates.Load() != 1 || f.prov2.creates.Load() != 1 {
		t.Fatalf("creates: prov-1 %d prov-2 %d", f.prov1.creates.Load(), f.prov2.creates.Load())
	}
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("the create after the abandoned one: %d %s", code2, body2)
	}
	parsed := n1Insufficient(t, body2)
	if parsed["needed_micros"] != float64(prov2Cost+n1Cost10(t, f.prov1.rate)) {
		t.Fatalf("the abandoned order counted: %s", body2)
	}
}

func r6Create(t *testing.T, f *userFixture, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	forwarded, _ := f.prov1.lastCreateBody.Load().(string)
	return code, parsed, forwarded
}

func TestR7CreateAnswers200WithTheSandboxOfARealProvider(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base"})
	if code != http.StatusOK {
		t.Fatalf("create against a Daytona-shaped answer: code %d body %v", code, parsed)
	}
	if parsed["snapshot"] != "agentdna-base" || parsed["id"] == "" || parsed["provider_app_id"] == "" {
		t.Fatalf("create answer = %v", parsed)
	}
}

func TestR7CreateForwardsTheFieldsAProviderAcceptsByteForByte(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw := `{"snapshot":"agentdna-base","provider_app_id":"prov-1","name":"agent-7","env":{"B":"2","A":"1 é"},"labels":{"team":"x"},"sealed":false,"seal_id":"0123456789abcdef0123456789abcdef","publicPorts":[8080,3000],"user":"agent","target":"us","networkBlockAll":false,"networkAllowList":"10.0.0.0/8"}`
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", []byte(raw), nil)
	if code != http.StatusOK {
		t.Fatalf("create with provider fields: code %d body %s", code, resp)
	}
	forwarded, _ := f.prov1.lastCreateBody.Load().(string)
	for _, want := range []string{
		`"env":{"B":"2","A":"1 é"}`, `"labels":{"team":"x"}`, `"publicPorts":[8080,3000]`, `"name":"agent-7"`,
		`"seal_id":"0123456789abcdef0123456789abcdef"`, `"snapshot":"agentdna-base"`, `"user":"agent"`, `"target":"us"`,
		`"networkBlockAll":false`, `"networkAllowList":"10.0.0.0/8"`, `"sealed":false`,
	} {
		if !strings.Contains(forwarded, want) {
			t.Fatalf("forwarded body lacks %s byte for byte: %s", want, forwarded)
		}
	}
	if strings.Contains(forwarded, "provider_app_id") {
		t.Fatalf("forwarded body carries a broker field: %s", forwarded)
	}
}

func TestR7CreateRefusesFieldsNoProviderAccepts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, field := range []string{"image", "registry", "public", "volumes", "autoStopInterval", "autoArchiveInterval", "autoDeleteInterval", "gpu", "class", "buildinfo", "linkedSandbox"} {
		before := f.prov1.creates.Load() + f.prov2.creates.Load()
		code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", field: "x"})
		if code != http.StatusBadRequest {
			t.Fatalf("%s: code %d, want 400", field, code)
		}
		if f.prov1.creates.Load()+f.prov2.creates.Load() != before {
			t.Fatalf("%s reached a provider", field)
		}
	}
}

func TestR7bCreateTakesA201AnswerAsCreated(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.oneShotStatus = http.StatusCreated
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("create against a 201 answer: code %d body %v", code, parsed)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderOpen || orders[0].SandboxID == "" {
		t.Fatalf("orders after a 201 create = %+v", orders)
	}
}

func TestR7bCreateTakesA202AnswerAsCreated(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.oneShotStatus = http.StatusAccepted
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("create against a 202 answer: code %d body %v", code, parsed)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderOpen || orders[0].SandboxID == "" {
		t.Fatalf("orders after a 202 create = %+v", orders)
	}
}

func TestR7bCreateBodyLimitIs256KiB(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	atLimit := r7bCreatePaddedTo(map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"}, 256*1024)
	if len(atLimit) != 256*1024 {
		t.Fatalf("create body length = %d, want 262144", len(atLimit))
	}
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", atLimit, nil)
	if code != http.StatusOK {
		t.Fatalf("create at 256 KiB: code %d body %s", code, resp)
	}
	over := r7bCreatePaddedTo(map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"}, 256*1024+1)
	if len(over) != 256*1024+1 {
		t.Fatalf("create body length = %d, want 262145", len(over))
	}
	code, resp = f.call(t, http.MethodPost, "/api/sandbox", over, nil)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("create over 256 KiB: code %d, want 413", code)
	}
}

func TestR7bCreateRefusesANameContainingADot(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	before := f.prov1.creates.Load() + f.prov2.creates.Load()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "name": "agent.7"})
	if code != http.StatusBadRequest {
		t.Fatalf("create with a dotted name: code %d body %v, want 400", code, parsed)
	}
	if f.prov1.creates.Load()+f.prov2.creates.Load() != before {
		t.Fatal("a dotted name reached a provider")
	}
	orders, _ := f.store.ListOrdersByAccount(t.Context(), "acc-1")
	if len(orders) != 0 {
		t.Fatalf("a dotted name created an order that the provider then refused: %+v", orders)
	}
}

func (a accountInterrupted) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	a.during()
	return a.stubAccount.Verdict(ctx, accountID, principalID, keyID)
}

func (a accountInterrupted) Verdicts(ctx context.Context, entries []VerdictEntry) ([]VerdictAnswer, error) {
	return VerdictsOneByOne(ctx, a.Verdict, entries)
}

func TestL3APrincipalScopeCountsOnlyItsOwnOrders(t *testing.T) {
	f := newUserFixture(t)
	ctx := context.Background()
	oa := openOrder("ord-a", "prov-1", "sbx-a", "acc-1", "pr-1", f.addr)
	ob := openOrder("ord-b", "prov-1", "sbx-b", "acc-1", "pr-2", f.addr)
	for _, o := range []*Order{oa, ob} {
		if err := f.store.CreateOrder(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	otherCost := l3OrderCost(oa)
	newCost := l3OrderCost(ob)
	left := newCost + otherCost - 1
	verdict := Verdict{Serve: true, PrincipalID: "pr-2", KeyID: f.addr,
		Scopes: []Scope{{Kind: "principal", ID: "pr-2", LeftMicros: &left}}}
	cover := f.br.scopeCover(ctx, "acc-1", ob.ID, verdict, newCost, true)
	if cover.Err != nil {
		t.Fatal(cover.Err)
	}
	if cover.Short {
		t.Fatalf("a principal's start was refused for another principal's sandbox: %+v", cover)
	}
	mine := left - 1
	verdict.Scopes = []Scope{{Kind: "principal", ID: "pr-1", LeftMicros: &mine}}
	cover = f.br.scopeCover(ctx, "acc-1", ob.ID, verdict, newCost, true)
	if !cover.Short {
		t.Fatal("a principal's own order no longer counts against the budget")
	}
}

func TestL3ACreateAsksAtMostThreeProviders(t *testing.T) {
	f := newUserFixture(t)
	now := f.br.Now()
	for i := 0; i < 5; i++ {
		appID := fmt.Sprintf("prov-%03d", i)
		d24Listing(t, f.store, appID, now)
		snaps := []SnapshotSize{{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}
		if _, err := f.store.ReplaceProviderSnapshots(context.Background(), appID, snaps); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int64
	gw := &l3Gateway{script: func(c l3Call) (int, []byte, error) {
		if c.method == http.MethodPost && c.path == "/api/sandbox" {
			calls.Add(1)
			return http.StatusServiceUnavailable, []byte(`{"error":"later"}`), nil
		}
		return http.StatusOK, []byte(`{}`), nil
	}}
	f.br.ProviderGateway = gw
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("a create with only failing providers answered %d, want 503", code)
	}
	if got := int(calls.Load()); got != 3 {
		t.Fatalf("the create asked %d providers, want 3", got)
	}
}

func TestN1SecondCreateIsRefusedWhileTheFirstRuns(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	f.n1SetServeLeft(cost + 130)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("first create: %d %s", code, body)
	}
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("second create while the first runs: %d %s", code2, body2)
	}
	parsed := n1Insufficient(t, body2)
	if parsed["needed_micros"] != float64(2*cost) || parsed["left_micros"] != float64(cost+130) {
		t.Fatalf("refusal body = %s", body2)
	}
	if f.prov1.creates.Load()+f.prov2.creates.Load() != 1 {
		t.Fatal("the refused create reached a provider")
	}
	sbx := n1SandboxIDs(t, f)[0]
	code3, body3 := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/stop", nil, nil)
	if code3 != http.StatusOK {
		t.Fatalf("stop: %d %s", code3, body3)
	}
	n1Window(t, f, "prov-1", sbx, f.br.Now().Unix(), 30)
	n1RestWindow(t, f, "prov-1", sbx, f.br.Now().Unix()+60)
	code4, body4 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code4 != http.StatusOK {
		t.Fatalf("create after the first is at rest: %d %s", code4, body4)
	}
	second := n1SandboxIDs(t, f)
	var newest string
	for _, id := range second {
		if id != sbx {
			newest = id
		}
	}
	code5, body5 := f.call(t, http.MethodDelete, "/api/sandbox/"+newest, nil, nil)
	if code5 != http.StatusOK {
		t.Fatalf("delete: %d %s", code5, body5)
	}
	code6, body6 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code6 != http.StatusOK {
		t.Fatalf("create after the delete: %d %s", code6, body6)
	}
}

func TestN1TwentyCreatesAtOnceGetOnlyWhatTheMoneyCovers(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	f.n1SetServeLeft(3 * cost)
	type result struct {
		code int
	}
	results := make([]result, 20)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
			results[i].code = code
		}(i)
	}
	wg.Wait()
	accepted, refused := 0, 0
	for _, r := range results {
		switch r.code {
		case http.StatusOK:
			accepted++
		case http.StatusForbidden:
			refused++
		default:
			t.Fatalf("unexpected answer %d", r.code)
		}
	}
	if f.prov1.creates.Load()+f.prov2.creates.Load() != 3 {
		t.Fatalf("creates that reached a provider = %d, want 3", f.prov1.creates.Load()+f.prov2.creates.Load())
	}
	if accepted != 3 || refused != 17 {
		t.Fatalf("accepted %d refused %d, want 3 and 17", accepted, refused)
	}
}

func TestN1KeyScopeCountsOnlyItsOrdersAndAccountScopeAll(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	n1OpenOrder(t, f, "n1-o1", "sbx-o1", "pr-1", f.addr)
	n1OpenOrder(t, f, "n1-o2", "sbx-o2", "pr-2", "key-2")
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{
		{Kind: "key", ID: f.addr, LeftMicros: left(2 * cost)},
		{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)},
	}}
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create under a key scope that covers only that key's orders: %d %s", code, body)
	}
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{
		{Kind: "key", ID: f.addr, LeftMicros: left(1_000_000_000)},
		{Kind: "account", ID: "acc-1", LeftMicros: left(2 * cost)},
	}}
	code2, body2 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("create under an account scope that counts every order: %d %s", code2, body2)
	}
	parsed := n1Insufficient(t, body2)
	if parsed["needed_micros"] != float64(4*cost) {
		t.Fatalf("the account scope did not count every order: %s", body2)
	}
}

func TestN1BrokerRestartStillRefusesTheSecondCreate(t *testing.T) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	cost := n1Cost10(t, f.prov1.rate)
	f.n1SetServeLeft(cost + 130)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("first create: %d %s", code, body)
	}
	f2 := n1FixtureOnStoreKey(t, f.store, f.br.Key)
	f2.br.ProviderGateway = NewGateway(f2.br.Key, f2.br.AppID, false)
	f2.n1SetServeLeft(cost + 130)
	code2, body2 := f2.call(t, http.MethodPost, "/api/sandbox", createBody(f2, nil), nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("second create after a broker restart: %d %s", code2, body2)
	}
	n1Insufficient(t, body2)
}

func TestSandboxIDTheLeftoverPathIgnoresSuchAnID(t *testing.T) {
	f := newUsageFixture(t)
	b10AbandonedOrder(t, f, "ord-dead", "acc-1", "pr-1", "key-1")
	for name, id := range map[string]string{"dot-dot-slash": "../x", "40KB": strings.Repeat("a", 40<<10)} {
		item := b10LeftoverItem(id, "ord-dead", "acc-1")
		_, _, code, answers := b10Report(t, f, []map[string]any{item})
		if code != 200 {
			t.Fatalf("%s: report: %d", name, code)
		}
		if answers[id].Verdict != "stop" || answers[id].Reason != "unknown_order" {
			t.Fatalf("%s: answer %+v, want stop/unknown_order", name, answers[id])
		}
		rows := b10DeleteRows(t, f)
		if len(rows) != 0 {
			t.Fatalf("%s: delete rows queued: %+v, want none", name, rows)
		}
	}
}

func TestSandboxIDTheReaperIgnoresSuchAnID(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	clock := &clockBox{t: f.br.Now()}
	f.br.Now = clock.Now
	ctx := time.Unix(1800000000, 0)
	o := openOrder("ord-bad-id", "prov-1", "", "acc-1", "pr-1", "key-1")
	o.State = OrderPlacing
	o.CreatedAt, o.UpdatedAt = ctx.Unix()-400, ctx.Unix()-400
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SavePlacingForward(context.Background(), "ord-bad-id", "prov-1", []byte(`{}`), []byte(`{}`), ctx.Unix()-400); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = d20GatewayWithID("../x")
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, _ := f.store.DueProviderDeletes(context.Background(), farFuture)
	if len(rows) != 0 {
		t.Fatalf("delete rows queued: %+v, want none", rows)
	}
	if got := len(rec.ofKind(alert.Kind("invalid_sandbox_id"))); got > 1 {
		t.Fatalf("alerts of the new kind: %d, want at most 1 per pass", got)
	}
	if d23OpenOrder(t, f.store, "ord-bad-id").State != OrderPlacing {
		t.Fatalf("a create answer with an invalid id must not decide the order: %+v", d23OpenOrder(t, f.store, "ord-bad-id"))
	}
}
