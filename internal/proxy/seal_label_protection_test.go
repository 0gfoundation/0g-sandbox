package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

var callerSealLabels = map[string]string{
	"0g-sealed":  "true",
	"0g-seal-id": "ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100",
	"0g-image":   "attacker.example/evil:latest",
}

func sealLabelsAbsent(t *testing.T, labels map[string]any) {
	t.Helper()
	for k, want := range callerSealLabels {
		for lk, lv := range labels {
			if lk == k && lv == want {
				t.Errorf("the caller's %s label must not survive the create: %v", k, lv)
			}
		}
	}
}

func TestInjectOwnerDropsCallerSealLabelsOnAnUnsealedCreate(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{"labels": callerSealLabels, "snapshot": "snap-x"})
	out, err := InjectOwner(raw, "0xW")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	labels, _ := m["labels"].(map[string]any)
	if labels == nil {
		t.Fatal("no labels")
	}
	sealLabelsAbsent(t, labels)
}

func TestInjectOwnerKeepsOnlyItsOwnSealedLabelOnASealedCreate(t *testing.T) {
	body := map[string]any{"sealed": true, "snapshot": "snap-x", "labels": callerSealLabels}
	raw, _ := json.Marshal(body)
	out, err := InjectOwner(raw, "0xW")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	labels, _ := m["labels"].(map[string]any)
	if labels[sealedLabel] != "true" {
		t.Errorf("a sealed create must carry the provider's own sealed label, got %v", labels)
	}
	if id, ok := labels["0g-seal-id"]; ok {
		t.Errorf("the caller's seal id must not survive: %v", id)
	}
	if img, ok := labels[imageLabel]; ok && img != "snapshot:snap-x" {
		t.Errorf("the image label must come from the create's snapshot, got %v", img)
	}
}

func TestWalletRouteCreateDropsCallerSealLabels(t *testing.T) {
	srv, captured := mockDaytona(t, nil)
	dtona := daytona.NewClient(srv.URL, "key")
	r := newTestEngine(dtona, &mockBilling{}, "0xMYWALLET")
	body, _ := json.Marshal(map[string]any{"snapshot": "snap-x", "labels": callerSealLabels})
	req := httptest.NewRequest(http.MethodPost, "/api/sandbox", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var fwd map[string]any
	if err := json.Unmarshal((*captured)[0], &fwd); err != nil {
		t.Fatal(err)
	}
	labels, _ := fwd["labels"].(map[string]any)
	if labels == nil {
		t.Fatal("no labels forwarded")
	}
	sealLabelsAbsent(t, labels)
}

func TestAccountRouteCreateDropsCallerSealLabels(t *testing.T) {
	f := newAccountRouteFixture(t, nil)
	body, _ := json.Marshal(map[string]any{"snapshot": "snap-x", "labels": callerSealLabels})
	w := f.do(t, http.MethodPost, "/api/sandbox", body, createPayload("o-seal"))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	sealLabelsAbsent(t, lastLabels(t, f.captured))
}

func TestMergeProtectedLabelsKeepsTheLiveSealLabels(t *testing.T) {
	current := map[string]string{
		"0g-seal-id": "11223344556677889900aabbccddeeff11223344556677889900aabbccddeeff",
		"0g-image":   "registry/real:1",
		sealedLabel:  "true",
	}
	payload := map[string]any{"labels": map[string]any{
		"0g-seal-id": "0000000000000000000000000000000000000000000000000000000000000000",
		"0g-image":   "attacker.example/evil:latest",
		"0g-sealed":  "false",
		"team":       "yes",
	}}
	raw, _ := json.Marshal(payload)
	out, err := MergeProtectedLabels(raw, current)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	labels, _ := m["labels"].(map[string]any)
	for k, want := range current {
		if labels[k] != want {
			t.Errorf("a label update must keep the live %s, got %v", k, labels[k])
		}
	}
	if labels["team"] != "yes" {
		t.Errorf("non-protected labels stay the caller's: %v", labels)
	}
}
