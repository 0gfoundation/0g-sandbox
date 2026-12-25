package accounthttp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

type exactWireItem struct {
	EventID        string `json:"event_id"`
	WindowStart    int64  `json:"window_start"`
	WindowEnd      int64  `json:"window_end"`
	AccountID      string `json:"account_id"`
	PrincipalID    string `json:"principal_id"`
	KeyID          string `json:"key_id"`
	SKU            string `json:"sku"`
	Unit           string `json:"unit"`
	QuantityMicros int64  `json:"quantity_micros"`
	RateMicros     int64  `json:"rate_micros"`
	AmountMicros   int64  `json:"amount_micros"`
	ProviderID     string `json:"provider_id"`
	ProviderMicros int64  `json:"provider_micros"`
	Resource       string `json:"resource"`
}

func fiveItems() []acctbroker.UsageItemReport {
	ids := []string{"a", "b", "c", "d", "e"}
	items := make([]acctbroker.UsageItemReport, 5)
	for i := range items {
		items[i] = acctbroker.UsageItemReport{
			EventID:        repeat(ids[i], 64),
			WindowStart:    1800000000,
			WindowEnd:      1800000060,
			AccountID:      keyAccountID,
			PrincipalID:    keyPrincipalID,
			KeyID:          keyKeyID,
			SKU:            "cpu",
			Unit:           "cpu-seconds",
			QuantityMicros: 1000,
			RateMicros:     2000,
			AmountMicros:   2000,
			ProviderMicros: 2000,
			ProviderID:     "prov-1",
			Resource:       "",
		}
	}
	return items
}

func repeat(s string, n int) string {
	out := ""
	for len(out) < n {
		out += s
	}
	return out[:n]
}

func TestReportUsageSendsExactlyTheFieldsAndTakesTheOutcomes(t *testing.T) {
	key := testKey(t)
	var seen []exactWireItem
	var rejected bool
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		dec := json.NewDecoder(bytesReader(body))
		dec.DisallowUnknownFields()
		var req struct {
			Items []exactWireItem `json:"items"`
		}
		if err := dec.Decode(&req); err != nil {
			rejected = true
			t.Errorf("the report's body is not exactly the agreed fields: %v", err)
		} else {
			seen = req.Items
		}
		w.Write(answer(t, "usage.json"))
	})
	c := newTestClient(t, srv.URL, key)
	outcomes, verdicts, err := c.ReportUsage(context.Background(), fiveItems())
	if err != nil {
		t.Fatal(err)
	}
	if rejected {
		t.Fatal("the server refused the report's shape")
	}
	if len(seen) != 5 {
		t.Fatalf("the client sent %d items", len(seen))
	}
	first := seen[0]
	if first.EventID != repeat("a", 64) || first.WindowStart != 1800000000 || first.WindowEnd != 1800000060 ||
		first.AccountID != keyAccountID || first.PrincipalID != keyPrincipalID || first.KeyID != keyKeyID ||
		first.SKU != "cpu" || first.Unit != "cpu-seconds" || first.QuantityMicros != 1000 ||
		first.RateMicros != 2000 || first.AmountMicros != 2000 || first.ProviderID != "prov-1" ||
		first.ProviderMicros != 2000 || first.Resource != "" {
		t.Fatalf("the first item went out as %+v", first)
	}
	wantOutcomes := []struct {
		outcome string
		reason  string
	}{
		{"applied", ""},
		{"duplicate", ""},
		{"held", ""},
		{"event_id_collision", ""},
		{"rejected", "too_old"},
	}
	if len(outcomes) != 5 {
		t.Fatalf("%d outcomes came back", len(outcomes))
	}
	for i, o := range outcomes {
		if o.EventID != repeat(string(rune('a'+i)), 64) || o.Outcome != wantOutcomes[i].outcome ||
			o.Reason != wantOutcomes[i].reason {
			t.Fatalf("outcome %d came back as %+v", i, o)
		}
	}
	if len(verdicts) != 1 {
		t.Fatalf("%d verdicts came back", len(verdicts))
	}
	if verdicts[0].AccountID != keyAccountID || !verdicts[0].Serve || verdicts[0].Cursor != 4714 {
		t.Fatalf("the verdict came back as %+v", verdicts[0])
	}
}

func TestReportUsageOfNothingSendsNothing(t *testing.T) {
	key := testKey(t)
	var calls int
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls++
		w.Write([]byte(`{"outcomes":[],"verdicts":[],"cursor":1}`))
	})
	c := newTestClient(t, srv.URL, key)
	outcomes, _, err := c.ReportUsage(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != 0 {
		t.Fatalf("%d outcomes came back for no items", len(outcomes))
	}
	if calls != 0 {
		t.Fatalf("the client sent %d requests for no items", calls)
	}
}

func TestReportUsageRefusesMoreThanAThousandBeforeSending(t *testing.T) {
	key := testKey(t)
	var calls int
	srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
		calls++
		var req struct {
			Items []struct {
				EventID string `json:"event_id"`
			} `json:"items"`
		}
		json.Unmarshal(body, &req)
		raw, _ := json.Marshal(struct {
			Outcomes []map[string]string `json:"outcomes"`
			Verdicts []any               `json:"verdicts"`
			Cursor   int64               `json:"cursor"`
		}{repeatApplied(req.Items), []any{}, 1})
		w.Write(raw)
	})
	c := newTestClient(t, srv.URL, key)
	items := make([]acctbroker.UsageItemReport, 1001)
	for i := range items {
		items[i] = fiveItems()[0]
		items[i].EventID = fmt.Sprintf("%064d", i)
	}
	if _, _, err := c.ReportUsage(context.Background(), items); err == nil {
		t.Fatal("a report of 1001 items passed")
	}
	if calls != 0 {
		t.Fatalf("the client sent %d requests for a report it refuses", calls)
	}
	if _, _, err := c.ReportUsage(context.Background(), items[:1000]); err != nil {
		t.Fatalf("a report of exactly 1000 items was refused: %v", err)
	}
	if calls != 1 {
		t.Fatalf("the client sent %d requests", calls)
	}
}

func TestReportUsageRefusesAMiscountedAnswer(t *testing.T) {
	cases := []struct {
		name string
		mut  func(t *testing.T, whole map[string]any)
	}{
		{"short", func(t *testing.T, whole map[string]any) {
			whole["outcomes"] = whole["outcomes"].([]any)[:4]
		}},
		{"long", func(t *testing.T, whole map[string]any) {
			whole["outcomes"] = append(whole["outcomes"].([]any), whole["outcomes"].([]any)[0])
		}},
		{"swapped", func(t *testing.T, whole map[string]any) {
			list := whole["outcomes"].([]any)
			list[1], list[2] = list[2], list[1]
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			key := testKey(t)
			srv := newAccountServer(t, key, func(w http.ResponseWriter, r *http.Request, body []byte) {
				var whole map[string]any
				json.Unmarshal(answer(t, "usage.json"), &whole)
				tc.mut(t, whole)
				raw, _ := json.Marshal(whole)
				w.Write(raw)
			})
			c := newTestClient(t, srv.URL, key)
			if _, _, err := c.ReportUsage(context.Background(), fiveItems()); err == nil {
				t.Fatalf("a %s answer passed", tc.name)
			}
		})
	}
}

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }

func repeatApplied(items []struct {
	EventID string `json:"event_id"`
}) []map[string]string {
	out := make([]map[string]string, len(items))
	for i, it := range items {
		out[i] = map[string]string{"event_id": it.EventID, "outcome": "applied"}
	}
	return out
}
