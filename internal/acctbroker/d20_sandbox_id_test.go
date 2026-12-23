package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func d20GatewayWithID(id string) *b9Gateway {
	return &b9Gateway{script: func(c b9Call) (int, []byte, error) {
		if c.method == http.MethodPost {
			raw, _ := json.Marshal(map[string]any{"id": id, "cpu": 2, "memory": 4, "disk": 10})
			return 200, raw, nil
		}
		return 200, []byte(`{}`), nil
	}}
}

func d20Order(t *testing.T, s Store, id string) *Order {
	t.Helper()
	o, err := s.GetOrder(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return o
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
	if d20Order(t, f.store, "ord-"+strconv.FormatInt(orderSeq.Load(), 10)).State != OrderOpen {
		t.Fatal("the order did not open")
	}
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
	if d20Order(t, f.store, "ord-bad-id").State != OrderPlacing {
		t.Fatalf("a create answer with an invalid id must not decide the order: %+v", d20Order(t, f.store, "ord-bad-id"))
	}
}

func TestSandboxIDEveryPathThatBuildsAURLEscapesIt(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{script: func(c b9Call) (int, []byte, error) { return 200, []byte(`{}`), nil }}
	f.br.ProviderGateway = gw
	if err := f.store.EnqueueProviderDelete(context.Background(), "ord-old", "prov-1", "a b/c", []byte(`{}`), f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	gw.mu.Lock()
	paths := []string{}
	for _, c := range gw.calls {
		paths = append(paths, c.path)
	}
	gw.mu.Unlock()
	found := false
	for _, p := range paths {
		if p == "/api/sandbox/a%20b%2Fc" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the queued delete of a legacy id went out as %v, want the id escaped", paths)
	}

	if err := f.store.CreateOrder(context.Background(), openOrder("ord-txt", "prov-1", "a b", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	code, body := f.call(t, http.MethodGet, "/api/sandbox/a%20b", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get a sandbox whose id needs escaping: %d %s", code, body)
	}
	gw.mu.Lock()
	paths = []string{}
	for _, c := range gw.calls {
		paths = append(paths, c.path)
	}
	gw.mu.Unlock()
	forwarded := ""
	for _, p := range paths {
		if strings.HasPrefix(p, "/api/sandbox/") && strings.Contains(p, "a") {
			forwarded = p
		}
	}
	if forwarded != "/api/sandbox/a%20b" {
		t.Fatalf("the forward went out as %q, want \"/api/sandbox/a%%20b\"", forwarded)
	}
}
