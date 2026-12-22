package acctbroker

import (
	"context"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func TestD2PanicInADeleteWorkerCountsAsAnAttemptAndAlerts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.ProviderGateway = r7bPanicGateway{}
	f.br.Now = func() time.Time { return time.Now() }
	if err := f.store.CreateOrder(context.Background(), &Order{ID: "ord-d2", ProviderAppID: "prov-1", SandboxID: "sbx-d2",
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-d2", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderOpen, CreatedAt: time.Now().Add(-time.Minute).Unix(), UpdatedAt: time.Now().Unix(),
		OpenedAt: time.Now().Add(-time.Minute).Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.EnqueueProviderDelete(context.Background(), "ord-d2", "prov-1", "sbx-d2", []byte(`{}`), time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), time.Now().Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}
	var row *ProviderDelete
	for i := range rows {
		if rows[i].OrderID == "ord-d2" {
			row = &rows[i]
		}
	}
	if row == nil {
		t.Fatal("the panicking delete was not kept for a retry")
	}
	if row.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (a recovered panic is a failed attempt)", row.Attempts)
	}
	if row.NextTryAt <= time.Now().Unix() {
		t.Fatalf("next try %d is not in the future", row.NextTryAt)
	}
	panics := rec.ofKind(alert.Kind("worker_panic"))
	if len(panics) != 1 {
		t.Fatalf("worker panic alerts = %d, want exactly 1 (%+v)", len(panics), rec.alerts)
	}
	if panics[0].severity != alert.SeverityCritical {
		t.Fatalf("worker panic alert severity %s, want critical", panics[0].severity)
	}
}

func TestD2PanicInAReaperChildIsRecoveredAndAlerts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.ProviderGateway = r7bPanicGateway{}
	now := time.Now()
	f.br.Now = func() time.Time { return now }
	o := &Order{ID: "ord-d2r", ProviderAppID: "prov-1", AccountID: "acc-1",
		PrincipalID: "pr-1", KeyID: "k-d2r", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderPlacing, CreatedAt: now.Add(-5 * time.Minute).Unix(), UpdatedAt: now.Unix()}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SavePlacingForward(context.Background(), "ord-d2r", "prov-1", []byte(`{}`), []byte(`{}`), now.Add(-2*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatalf("a child panic escaped the reaper pass: %v", err)
	}
	panics := rec.ofKind(alert.Kind("worker_panic"))
	if len(panics) != 1 {
		t.Fatalf("worker panic alerts = %d, want exactly 1 (%+v)", len(panics), rec.alerts)
	}
}

func TestD2PanicInARefresherChildAlerts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.br.ProviderGateway = r7bPanicGateway{}
	now := time.Now()
	f.br.Now = func() time.Time { return now }
	if err := f.store.CreateOrder(context.Background(), &Order{ID: "ord-d2f", ProviderAppID: "prov-1",
		SandboxID: "sbx-d2f", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-d2f", CPU: 1, MemGB: 1, DiskGB: 1,
		State: OrderOpen, CreatedAt: now.Add(-10 * time.Minute).Unix(),
		UpdatedAt: now.Add(-10 * time.Minute).Unix(), OpenedAt: now.Add(-10 * time.Minute).Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "k-d2f",
		Serve: true, RefreshedAt: now.Add(-time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	f.br.Accounts = r7bPanicAccount{}
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if panics := rec.ofKind(alert.Kind("worker_panic")); len(panics) != 1 {
		t.Fatalf("worker panic alerts = %d, want exactly 1 (%+v)", len(panics), rec.alerts)
	}
}
