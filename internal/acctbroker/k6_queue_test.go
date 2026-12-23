package acctbroker

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

type recordingAlerter struct {
	mu     sync.Mutex
	alerts []recordedAlert
}

type recordedAlert struct {
	kind     alert.Kind
	severity alert.Severity
	message  string
	details  map[string]any
}

func (a *recordingAlerter) Notify(ctx context.Context, kind alert.Kind, severity alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, recordedAlert{kind: kind, severity: severity, message: message, details: details})
}

func (a *recordingAlerter) ofKind(kind alert.Kind) []recordedAlert {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []recordedAlert
	for _, al := range a.alerts {
		if al.kind == kind {
			out = append(out, al)
		}
	}
	return out
}

func k6DeleteRows(t *testing.T, b *Broker) []ProviderDelete {
	t.Helper()
	rows, err := b.Store.DueProviderDeletes(context.Background(), b.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestK6MismatchDeleteIsRetriedUntilItLands(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	cl := &k6Clock{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.prov1.answerCpuDelta = 1
	f.prov1.failMode = "delete_503"
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusConflict {
		t.Fatalf("size mismatch: %d %s", code, body)
	}
	rows := k6DeleteRows(t, f.br)
	if len(rows) != 1 || rows[0].SandboxID == "" {
		t.Fatalf("the mismatch delete was not queued: %+v", rows)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.prov1.failMode = ""
	cl.advance(90 * time.Second)
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.prov1.deletes.Load(); got < 2 {
		t.Fatalf("mismatch delete not retried: %d attempts", got)
	}
	if rows := k6DeleteRows(t, f.br); len(rows) != 0 {
		t.Fatalf("a finished delete stayed due: %+v", rows)
	}
	var doneFlag int64
	if err := f.store.db.QueryRow(`SELECT done FROM provider_deletes`).Scan(&doneFlag); err != nil {
		t.Fatal(err)
	}
	if doneFlag != 1 {
		t.Fatalf("the finished delete row is not done=1")
	}
}

func TestK6DeleteGivesUpAfterADayAndAlerts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	cl := &k6Clock{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	if err := f.br.Store.EnqueueProviderDelete(context.Background(), "ord-g", "prov-1", "sbx-g", []byte(`{}`), cl.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.prov1.failMode = "delete_503"
	for i := 0; i < 30; i++ {
		cl.advance(90 * time.Minute)
		if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.ofKind(alert.KindProviderDeleteGaveUp)) == 0 {
		t.Fatal("no alert after 24h of failed deletes")
	}
	if rows := k6DeleteRows(t, f.br); len(rows) != 0 {
		t.Fatalf("an alerted row stayed due: %+v", rows)
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.prov1.deletes.Load(); got < 2 {
		t.Fatalf("the worker kept calling a gave-up row but only saw %d deletes", got)
	}
}
