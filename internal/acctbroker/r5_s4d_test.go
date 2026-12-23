package acctbroker

import (
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

func TestR5IdempotencyConflictAlertsThroughTheAlerter(t *testing.T) {
	f := r4P4Fixture(t)
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	f.report(t, nil)
	f.report(t, func(body map[string]any) {
		body["items"].([]map[string]any)[0]["run_secs"] = 10
	})
	n := 0
	for _, a := range rec.alerts {
		if a.kind == alert.Kind("idempotency_conflict") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("a repeat window with different numbers raised %d idempotency_conflict alerts, want 1", n)
	}
}
