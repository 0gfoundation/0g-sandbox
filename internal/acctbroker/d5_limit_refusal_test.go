package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestD5ALimitThatIsPresentIsRefusedWithTheFieldNamed(t *testing.T) {
	cases := []struct {
		name  string
		body  map[string]any
		field string
	}{
		{"empty providers", map[string]any{"providers": []string{}}, "providers"},
		{"providers not a list", map[string]any{"providers": "prov-1"}, "providers"},
		{"max hourly zero", map[string]any{"max_hourly_micros": 0}, "max_hourly_micros"},
		{"max hourly negative", map[string]any{"max_hourly_micros": -5}, "max_hourly_micros"},
		{"max hourly not a number", map[string]any{"max_hourly_micros": "1000"}, "max_hourly_micros"},
		{"max rate empty", map[string]any{"max_rate": map[string]any{}}, "max_rate"},
		{"max rate negative", map[string]any{"max_rate": map[string]any{"cpu_ksec_micros": -1}}, "cpu_ksec_micros"},
		{"an empty provider", map[string]any{"provider_app_id": ""}, "provider_app_id"},
		{"no provider", map[string]any{"provider_app_id": nil}, "provider_app_id"},
		{"an empty size", map[string]any{"size": map[string]any{}}, "size"},
		{"no size", map[string]any{"size": nil}, "size"},
		{"max rate unknown field", map[string]any{"max_rate": map[string]any{"surprise": 1}}, "surprise"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
			body := map[string]any{"snapshot": "agentdna-base"}
			for k, v := range tc.body {
				body[k] = v
			}
			raw, _ := json.Marshal(body)
			createsBefore := f.prov1.creates.Load() + f.prov2.creates.Load()
			code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
			if code != http.StatusBadRequest {
				t.Fatalf("code = %d body %s, want 400", code, resp)
			}
			var parsed map[string]any
			json.Unmarshal(resp, &parsed)
			if parsed["field"] != tc.field {
				t.Fatalf("body = %s, want field %s", resp, tc.field)
			}
			if f.prov1.creates.Load()+f.prov2.creates.Load() != createsBefore {
				t.Fatal("a refused create reached a provider")
			}
			orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
			if len(orders) != 0 {
				t.Fatalf("a refused create left orders behind: %+v", orders)
			}
		})
	}
}

func TestD5ALimitThatIsPresentIsAppliedToTheRemainingProviders(t *testing.T) {
	cases := []struct {
		name             string
		body             map[string]any
		wantCode         int
		wantProvider     string
		wantExcludedRate float64
	}{
		{"providers names one", map[string]any{"providers": []string{"prov-2"}}, http.StatusOK, "prov-2", 0},
		{"max rate present field only", map[string]any{"max_rate": map[string]any{"cpu_ksec_micros": 500}}, http.StatusOK, "prov-1", 0},
		{"max hourly admits the cheapest", map[string]any{"max_hourly_micros": 10000000}, http.StatusOK, "prov-1", 0},
		{"max rate below every provider", map[string]any{"max_rate": map[string]any{"mem_gb_ksec_micros": 50}}, http.StatusConflict, "", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
			body := map[string]any{"snapshot": "agentdna-base"}
			for k, v := range tc.body {
				body[k] = v
			}
			raw, _ := json.Marshal(body)
			code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
			if code != tc.wantCode {
				t.Fatalf("code = %d body %s, want %d", code, resp, tc.wantCode)
			}
			var parsed map[string]any
			json.Unmarshal(resp, &parsed)
			if tc.wantCode == http.StatusOK {
				if parsed["provider_app_id"] != tc.wantProvider {
					t.Fatalf("provider = %v body %s", parsed["provider_app_id"], resp)
				}
				return
			}
			if parsed["error"] != "no_provider" {
				t.Fatalf("body = %s", resp)
			}
			excluded, _ := parsed["excluded"].(map[string]any)
			if excluded["max_rate"] != tc.wantExcludedRate {
				t.Fatalf("excluded = %v body %s", excluded, resp)
			}
		})
	}
}
