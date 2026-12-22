package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

type d10Alerter struct {
	mu     sync.Mutex
	alerts []alert.Entry
}

func (a *d10Alerter) Notify(ctx context.Context, kind alert.Kind, severity alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, alert.Entry{Kind: kind, Severity: severity, Message: message, Details: details})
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

func d10HeldOrder(t *testing.T, f *userFixture, id, provider, sandbox string, state OrderState) string {
	t.Helper()
	o := openOrder(id, provider, sandbox, "acc-1", "pr-held", "key-held")
	if state == OrderAbandoned {
		o.State = OrderPlacing
	}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	switch state {
	case OrderClosed:
		if err := f.store.SetOrderForward(context.Background(), id, OrderClosed, f.br.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	case OrderAbandoned:
		if err := f.store.AbandonPlacing(context.Background(), id, f.br.Now().Unix()); err != nil {
			t.Fatal(err)
		}
	}
	return id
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

func llProv(t *testing.T, f *userFixture, appID string) *fakeProviderServer {
	t.Helper()
	if appID == "prov-1" {
		return f.prov1
	}
	return f.prov2
}

func TestD10DuplicateIDsAcrossProvidersMigrateClean(t *testing.T) {
	f := newUserFixture(t)
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-dup-1", "prov-1", "sbx-dup", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-dup-2", "prov-2", "sbx-dup", "acc-1", "pr-1", "key-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE orders SET state='closed', closed_at=1 WHERE id='ord-dup-2'`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Migrate(); err != nil {
		t.Fatalf("migrate on a database with duplicate sandbox ids: %v", err)
	}
}
