package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

var accountProtected = []string{
	"0g-billing",
	"0g-principal",
	"0g-key",
	"0g-order",
	"0g-rate",
}

func hasCaseVariant(m map[string]any, key string) bool {
	for k := range m {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

func TestInjectOwner_DropsAccountLabels_CaseInsensitive(t *testing.T) {
	body := []byte(`{"labels":{
		"0G-BILLING":"account",
		"0g-Principal":"p",
		"0G-KEY":"0xk",
		"0g-ORDER":"o",
		"0G-RATE":"1:2:3",
		"team":"ok"}}`)
	out, err := InjectOwner(body, "0xW")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(out, &m) //nolint:errcheck
	labels, _ := m["labels"].(map[string]any)
	if labels == nil {
		t.Fatal("no labels")
	}
	for _, k := range accountProtected {
		if hasCaseVariant(labels, k) {
			t.Errorf("caller-supplied %s must be dropped", k)
		}
	}
	if labels["team"] != "ok" {
		t.Error("unrelated label must survive")
	}
	if labels[ownerLabel] != "0xW" {
		t.Error("owner label missing")
	}
}

func TestInjectOwner_DropsAccountLabels_TopLevelNotFound_Daytona(t *testing.T) {
	srv, captured := mockDaytona(t, nil)
	dtona := daytona.NewClient(srv.URL, "key")
	r := newTestEngine(dtona, &mockBilling{}, "0xW")

	body := []byte(`{"snapshot":"snap-x","labels":{
		"0g-billing":"account","0g-principal":"p","0g-key":"0xk","0g-order":"o","0g-rate":"1:2:3",
		"env":"x"}}`)
	req := httptest.NewRequest(http.MethodPost, "/api/sandbox", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(httptest.NewRecorder(), req)

	if len(*captured) == 0 {
		t.Fatal("no create captured")
	}
	var fwd map[string]any
	json.Unmarshal((*captured)[0], &fwd) //nolint:errcheck
	labels, _ := fwd["labels"].(map[string]any)
	for _, k := range accountProtected {
		if labels != nil && hasCaseVariant(labels, k) {
			t.Errorf("%s reached Daytona's create request", k)
		}
	}
	if labels == nil || labels["env"] != "x" {
		t.Error("unrelated label must survive")
	}
}

func TestMergeProtectedLabels_KeepsAccountLabelsFromLive(t *testing.T) {
	current := map[string]string{
		ownerLabel:     "0xOWNER",
		"0g-billing":   "account",
		"0g-principal": "p1",
		"0g-key":       "0xk",
		"0g-order":     "o1",
		"0g-rate":      "1:2:3",
	}
	body := `{"labels":{"0G-BILLING":"chain","0g-PRINCIPAL":"x","0G-KEY":"y","0g-Order":"z","0G-RATE":"9:9:9"}}`
	labels := mergedLabels(t, body, current)
	for _, k := range accountProtected {
		if labels[k] == nil {
			t.Errorf("live %s must be re-injected", k)
		}
	}
	if labels["0g-principal"] != "p1" {
		t.Errorf("0g-principal: got %v want p1", labels["0g-principal"])
	}
	if labels["0g-billing"] != "account" {
		t.Errorf("0g-billing: got %v want account", labels["0g-billing"])
	}
}

func TestMergeProtectedLabels_NoAccountLabelsWhenNoneLive(t *testing.T) {
	labels := mergedLabels(t, `{"labels":{"env":"x"}}`, map[string]string{ownerLabel: "0xOWNER"})
	for _, k := range accountProtected {
		if labels[k] != nil {
			t.Errorf("%s must not be invented when the live sandbox has none, got %v", k, labels[k])
		}
	}
	if labels["env"] != "x" {
		t.Error("caller label lost")
	}
}

func TestHandleLabels_AccountLabelsNotOverridable(t *testing.T) {
	sb := daytona.Sandbox{
		ID: "sb-mine",
		Labels: map[string]string{
			ownerLabel:     "0xOWNER",
			"0g-billing":   "broker-copy",
			"0g-principal": "p1",
			"0g-key":       "0xk",
			"0g-order":     "o1",
			"0g-rate":      "1:2:3",
		},
	}
	srv, captured := mockDaytona(t, []daytona.Sandbox{sb})
	dtona := daytona.NewClient(srv.URL, "key")
	r := newTestEngine(dtona, &mockBilling{}, "0xOWNER")

	payload := []byte(`{"labels":{"0G-BILLING":"evil","0g-principal":"evil2","env":"keep"}}`)
	req := httptest.NewRequest(http.MethodPut, "/api/sandbox/sb-mine/labels", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var labels map[string]any
	for _, b := range *captured {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if l, ok := m["labels"].(map[string]any); ok {
				labels = l
			}
		}
	}
	if labels == nil {
		t.Fatal("forwarded labels body not captured")
	}
	if labels["0g-billing"] != "broker-copy" {
		t.Errorf("live 0g-billing must survive replace, got %v", labels["0g-billing"])
	}
	if labels["0g-principal"] != "p1" {
		t.Errorf("live 0g-principal must survive replace, got %v", labels["0g-principal"])
	}
	if labels["env"] != "keep" {
		t.Error("caller label lost")
	}
}
