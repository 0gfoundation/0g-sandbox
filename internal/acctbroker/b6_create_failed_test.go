package acctbroker

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func b6TryProviders(t *testing.T, script func(c b9Call) (int, []byte, error)) (int, map[string]any, string) {
	t.Helper()
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{}
	gw.script = script
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	return code, parsed, string(body)
}

func b6WantTried(t *testing.T, parsed map[string]any, want []map[string]any) {
	t.Helper()
	tried, ok := parsed["tried"].([]any)
	if !ok {
		t.Fatalf("no tried list: %v", parsed)
	}
	if len(tried) != len(want) {
		t.Fatalf("tried = %v, want %v", tried, want)
	}
	for i, w := range want {
		got, ok := tried[i].(map[string]any)
		if !ok {
			t.Fatalf("tried[%d] = %v", i, tried[i])
		}
		for k, v := range w {
			if got[k] != v {
				t.Fatalf("tried[%d].%s = %v (%v), want %v", i, k, got[k], tried, v)
			}
		}
	}
}

func TestB6AFailedCreateSaysWhatEachProviderAnswered(t *testing.T) {
	code, parsed, body := b6TryProviders(t, func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-1" {
			return http.StatusServiceUnavailable, []byte(`{"error":"prov-1 is on fire"}`), nil
		}
		return 0, nil, fmt.Errorf("%w: dial refused", ErrRequestUnsent)
	})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d body %s", code, body)
	}
	if parsed["error"] != "create_failed" {
		t.Fatalf("body = %s", body)
	}
	b6WantTried(t, parsed, []map[string]any{
		{"provider_app_id": "prov-1", "status": float64(503), "error": "prov-1 is on fire"},
		{"provider_app_id": "prov-2", "status": float64(0), "error": ""},
	})
}

func TestB6TheProviderErrorTextIsCleanedAndCapped(t *testing.T) {
	long := strings.Repeat("x", 230) + "\x01\n" + strings.Repeat("y", 30)
	payload, err := json.Marshal(map[string]any{"error": long})
	if err != nil {
		t.Fatal(err)
	}
	code, parsed, body := b6TryProviders(t, func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-1" {
			return http.StatusServiceUnavailable, payload, nil
		}
		return http.StatusConflict, []byte(`{"error":"rate_mismatch","rate":{"cpu_ksec_micros":1,"mem_gb_ksec_micros":2,"disk_gb_kmin_micros":3}}`), nil
	})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d body %s", code, body)
	}
	b6WantTried(t, parsed, []map[string]any{
		{"provider_app_id": "prov-1", "status": float64(503), "error": strings.Repeat("x", 200)},
		{"provider_app_id": "prov-2", "status": float64(409), "error": "rate_mismatch"},
	})
}

func TestB6ARateMismatchOnEveryCandidateEndsCreateFailed(t *testing.T) {
	mismatch := []byte(`{"error":"rate_mismatch","rate":{"cpu_ksec_micros":1,"mem_gb_ksec_micros":2,"disk_gb_kmin_micros":3}}`)
	code, parsed, body := b6TryProviders(t, func(c b9Call) (int, []byte, error) {
		return http.StatusConflict, mismatch, nil
	})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("code = %d body %s", code, body)
	}
	if parsed["error"] != "create_failed" {
		t.Fatalf("body = %s", body)
	}
	b6WantTried(t, parsed, []map[string]any{
		{"provider_app_id": "prov-1", "status": float64(409), "error": "rate_mismatch"},
		{"provider_app_id": "prov-2", "status": float64(409), "error": "rate_mismatch"},
	})
	if gwCalls := parsed["tried"]; gwCalls == nil {
		t.Fatal("no tried list")
	}
	_ = appauth.Rate{}
}

func TestB6AnUnansweredCreateIsStill504WithoutTried(t *testing.T) {
	code, parsed, body := b6TryProviders(t, func(c b9Call) (int, []byte, error) {
		return 0, nil, fmt.Errorf("%w: connection closed", ErrRequestUnanswered)
	})
	if code != http.StatusGatewayTimeout {
		t.Fatalf("code = %d body %s", code, body)
	}
	if parsed["error"] != "create_unanswered" {
		t.Fatalf("body = %s", body)
	}
	if parsed["provider_app_id"] != "prov-1" {
		t.Fatalf("body = %s", body)
	}
	if _, has := parsed["tried"]; has {
		t.Fatalf("an unanswered create must not carry tried: %s", body)
	}
}
