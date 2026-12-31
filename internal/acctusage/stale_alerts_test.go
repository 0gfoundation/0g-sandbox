package acctusage

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

type detailAlerter struct {
	events []alertEvent
}

type alertEvent struct {
	kind     alert.Kind
	severity alert.Severity
	title    string
	fields   map[string]any
}

func (a *detailAlerter) Notify(_ context.Context, kind alert.Kind, severity alert.Severity, title string, fields map[string]any) {
	a.events = append(a.events, alertEvent{kind: kind, severity: severity, title: title, fields: fields})
}

func (a *detailAlerter) count(kind alert.Kind) int {
	n := 0
	for _, e := range a.events {
		if e.kind == kind {
			n++
		}
	}
	return n
}

func (a *detailAlerter) first(kind alert.Kind) *alertEvent {
	for i := range a.events {
		if a.events[i].kind == kind {
			return &a.events[i]
		}
	}
	return nil
}

func TestStaleEpisodeAlertsOncePerEpisode(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	alerter := &detailAlerter{}
	f.reporter.deps.Alerter = alerter
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-stale", "started")}}
	if err := f.ledger.MarkReportOK(context.Background(), anchor); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.status = http.StatusInternalServerError
	fb.mu.Unlock()
	f.clock.t = anchor + 601

	for i := 0; i < 2; i++ {
		if err := f.reporter.ReportOnce(context.Background()); err == nil {
			t.Fatal("a failing broker must fail the report cycle")
		}
	}
	if got := alerter.count("acctusage_provider_stale"); got != 1 {
		t.Fatalf("going stale must raise exactly one critical alert per episode, got %d", got)
	}
	e := alerter.first("acctusage_provider_stale")
	if e.severity != alert.SeverityCritical {
		t.Errorf("the stale alert must be critical, got %s", e.severity)
	}
	if !strings.Contains(e.title, "stale") {
		t.Errorf("the stale alert must say what happened, got %q", e.title)
	}
	if last, ok := e.fields["last_failure"].(string); !ok || !strings.Contains(last, "500") {
		t.Errorf("the stale alert must carry the last failure, got %v", e.fields["last_failure"])
	}
	if stopped, ok := e.fields["stopped"].(int); !ok || stopped != 1 {
		t.Errorf("the stale alert must count the sandboxes stopped, got %v", e.fields["stopped"])
	}

	fb.mu.Lock()
	fb.status = http.StatusOK
	fb.mu.Unlock()
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := alerter.count("acctusage_provider_recovered"); got != 1 {
		t.Fatalf("recovery must raise exactly one alert per episode, got %d", got)
	}
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := alerter.count("acctusage_provider_recovered"); got != 1 {
		t.Fatalf("a healthy reporter must not keep announcing recovery, got %d", got)
	}
	if got := alerter.count("acctusage_provider_stale"); got != 1 {
		t.Fatalf("no second stale episode happened, got %d", got)
	}
}

func TestUnsentBacklogOlderThanThirtyMinutesAlertsOnce(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	alerter := &detailAlerter{}
	f.reporter.deps.Alerter = alerter
	if err := f.ledger.AddWindow(context.Background(), seededWindow("sb-1", anchor, 60, false)); err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.MarkReportOK(context.Background(), anchor+1800); err != nil {
		t.Fatal(err)
	}
	fb.mu.Lock()
	fb.status = http.StatusUnauthorized
	fb.mu.Unlock()
	f.clock.t = anchor + 1901

	for i := 0; i < 2; i++ {
		if err := f.reporter.ReportOnce(context.Background()); err == nil {
			t.Fatal("a 401 must fail the report cycle")
		}
	}
	if got := alerter.count("acctusage_unsent_window_aged"); got != 1 {
		t.Fatalf("a window unsent past thirty minutes must warn exactly once per episode, got %d", got)
	}
	e := alerter.first("acctusage_unsent_window_aged")
	if e.severity != alert.SeverityWarning {
		t.Errorf("the backlog alert must be a warning, got %s", e.severity)
	}

	fb.mu.Lock()
	fb.status = http.StatusOK
	fb.mu.Unlock()
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.clock.t = anchor + 1901 + 60
	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := alerter.count("acctusage_unsent_window_aged"); got != 1 {
		t.Fatalf("a drained queue must not re-announce the same episode, got %d", got)
	}
}
