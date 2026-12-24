package acctbroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func r6SetSnaps(t *testing.T, p *fakeProviderServer, raw string) {
	t.Helper()
	p.snapshots.Store(raw)
}

func r6SnapList(entries []fakeSnapshotEntry) string {
	raw, _ := json.Marshal(entries)
	return string(raw)
}

func r6Create(t *testing.T, f *userFixture, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	forwarded, _ := f.prov1.lastCreateBody.Load().(string)
	return code, parsed, forwarded
}

func r6Excluded(parsed map[string]any) map[string]any {
	counts, _ := parsed["excluded"].(map[string]any)
	return counts
}

func TestR6RefreshReadsProviderSnapshots(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if f.prov1.snapshotHits.Load() < 1 {
		t.Fatalf("the broker never read /api/snapshots of prov-1: %d", f.prov1.snapshotHits.Load())
	}
	if f.prov2.snapshotHits.Load() < 1 {
		t.Fatalf("the broker never read /api/snapshots of prov-2: %d", f.prov2.snapshotHits.Load())
	}
}

func TestR6CreateNamesSnapshotOnly(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
}

func TestR6CreateWithoutSnapshotIsRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"name": "agent-1"})
	if code != http.StatusBadRequest {
		t.Fatalf("create without snapshot: code %d", code)
	}
	errMsg, _ := parsed["error"].(string)
	if !strings.Contains(errMsg, "snapshot") || !strings.Contains(errMsg, "size") {
		t.Fatalf("error message = %q", errMsg)
	}
}

func TestR6CreateRefusesTopLevelSizeFields(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, field := range []string{"cpu", "mem_gb", "disk_gb", "memory", "disk"} {
		code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", field: 2})
		if code != http.StatusBadRequest {
			t.Fatalf("%s: code %d", field, code)
		}
		errMsg, _ := parsed["error"].(string)
		if !strings.Contains(errMsg, "snapshot") || !strings.Contains(errMsg, "size") {
			t.Fatalf("%s: error message = %q", field, errMsg)
		}
	}
}

func TestR6CreatePlacesForwardedBodyWithoutSizeOrRoutingFields(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _, forwarded := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "name": "agent-1"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(forwarded), &got); err != nil {
		t.Fatal(err)
	}
	if got["snapshot"] != "agentdna-base" || got["name"] != "agent-1" {
		t.Fatalf("forwarded body lost user fields: %s", forwarded)
	}
	for _, field := range []string{"cpu", "mem_gb", "disk_gb", "memory", "disk", "provider_app_id", "providers", "max_rate", "size"} {
		if _, ok := got[field]; ok {
			t.Fatalf("forwarded body carries %s: %s", field, forwarded)
		}
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].CPU != 2 || orders[0].MemGB != 4 || orders[0].DiskGB != 10 {
		t.Fatalf("order size = %+v", orders)
	}
}

func TestR6CreateWithMatchingSizeSelectorIsPlaced(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base",
		"size": map[string]any{"cpu": 2, "mem_gb": 4, "disk_gb": 10}})
	if code != http.StatusOK {
		t.Fatalf("create with matching size: code %d", code)
	}
}

func TestR6CreateWithOtherSizeFindsNoProvider(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base",
		"size": map[string]any{"cpu": 4, "mem_gb": 8, "disk_gb": 10}})
	if code != http.StatusConflict || parsed["error"] != "no_provider" {
		t.Fatalf("create with other size: code %d body %v", code, parsed)
	}
	if r6Excluded(parsed)["snapshot"] != float64(2) {
		t.Fatalf("excluded counts = %v", r6Excluded(parsed))
	}
}

func TestR6CreateUnknownSnapshotCountsProviders(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "missing-snap"})
	if code != http.StatusConflict || parsed["error"] != "no_provider" {
		t.Fatalf("create with unknown snapshot: code %d body %v", code, parsed)
	}
	if r6Excluded(parsed)["snapshot"] != float64(2) {
		t.Fatalf("excluded counts = %v", r6Excluded(parsed))
	}
}

func TestR6CreateRoutesByOwnSizeCost(t *testing.T) {
	f := newUserFixture(t)
	r6SetSnaps(t, f.prov1, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 8, Mem: 8, Disk: 10}}))
	r6SetSnaps(t, f.prov2, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 1, Mem: 2, Disk: 10}}))
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
	if parsed["provider_app_id"] != "prov-2" {
		t.Fatalf("provider = %v", parsed["provider_app_id"])
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].ProviderAppID != "prov-2" ||
		orders[0].CPU != 1 || orders[0].MemGB != 2 || orders[0].DiskGB != 10 {
		t.Fatalf("order = %+v", orders)
	}
}

func TestR6CreateSizeMismatchQueuesDeleteAndAbandons(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerCpuDelta = 1
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusConflict || parsed["error"] != "size_mismatch" {
		t.Fatalf("size mismatch: code %d body %v", code, parsed)
	}
	sandbox, _ := parsed["sandbox"].(map[string]any)
	order, _ := parsed["order"].(map[string]any)
	if sandbox == nil || order == nil || sandbox["cpu"] != float64(3) || order["cpu"] != float64(2) {
		t.Fatalf("mismatch body = %v", parsed)
	}
	rows, err := f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SandboxID == "" {
		t.Fatalf("the mismatching sandbox is not queued for deletion: %+v", rows)
	}
	if f.prov1.deletes.Load() != 0 {
		t.Fatalf("the size check sent the delete itself: %d", f.prov1.deletes.Load())
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.prov1.deletes.Load() != 1 {
		t.Fatalf("mismatch delete not sent by the queue: %d", f.prov1.deletes.Load())
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders = %+v", orders)
	}
}

func TestR6CreateExcludesSnapshotsOutsideBounds(t *testing.T) {
	f := newUserFixture(t)
	r6SetSnaps(t, f.prov1, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 128, Mem: 4, Disk: 10}}))
	r6SetSnaps(t, f.prov2, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 2, Mem: 4, Disk: 10}}))
	f.addListings()
	code, parsed, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1",
		"size": map[string]any{"cpu": 128, "mem_gb": 4, "disk_gb": 10}})
	if code != http.StatusConflict || parsed["error"] != "no_provider" {
		t.Fatalf("out-of-bounds snapshot: code %d body %v", code, parsed)
	}
	if r6Excluded(parsed)["snapshot"] != float64(1) {
		t.Fatalf("excluded counts = %v", r6Excluded(parsed))
	}
}

func TestR6CreateExcludesInactiveSnapshots(t *testing.T) {
	f := newUserFixture(t)
	r6SetSnaps(t, f.prov1, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "creating", CPU: 2, Mem: 4, Disk: 10}}))
	r6SetSnaps(t, f.prov2, r6SnapList([]fakeSnapshotEntry{
		{Name: "agentdna-base", State: "active", CPU: 2, Mem: 4, Disk: 10}}))
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusConflict {
		t.Fatalf("inactive snapshot: code %d", code)
	}
}

func TestR6SnapshotItemsFormWithUnknownFields(t *testing.T) {
	f := newUserFixture(t)
	r6SetSnaps(t, f.prov1, `{"items":[{"name":"agentdna-base","state":"active","cpu":2,"mem":4,"disk":10,"extra":"x"}]}`)
	r6SetSnaps(t, f.prov2, `[]`)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("items form: code %d", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].CPU != 2 || orders[0].MemGB != 4 || orders[0].DiskGB != 10 {
		t.Fatalf("order = %+v", orders)
	}
}

func TestR6RefreshKeepsAtMost500SnapshotsPerProvider(t *testing.T) {
	f := newUserFixture(t)
	entries := []fakeSnapshotEntry{}
	for i := 0; i < 600; i++ {
		entries = append(entries, fakeSnapshotEntry{Name: fmt.Sprintf("snap-%03d", i), State: "active", CPU: 2, Mem: 4, Disk: 10})
	}
	r6SetSnaps(t, f.prov1, r6SnapList(entries))
	r6SetSnaps(t, f.prov2, `[]`)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "snap-499", "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("snapshot 499 not kept: code %d", code)
	}
	code2, _, _ := r6Create(t, f, map[string]any{"snapshot": "snap-550", "provider_app_id": "prov-1"})
	if code2 != http.StatusConflict {
		t.Fatalf("snapshot 550 kept past the cap: code %d", code2)
	}
}

func TestR6UsageChecksUseAdvertisedSize(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, _, _ := r6Create(t, f, map[string]any{"snapshot": "agentdna-base"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 {
		t.Fatalf("orders = %+v", orders)
	}
	windowStart := f.br.Now().Unix()
	f.br.Now = func() time.Time { return time.Unix(windowStart+60, 0) }
	report := map[string]any{"window_start": windowStart, "window_end": windowStart + 60,
		"items": []map[string]any{{"sandbox_id": orders[0].SandboxID, "order_id": orders[0].ID,
			"account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
			"run_secs": 30, "present": true, "closed": false}}}
	raw, _ := json.Marshal(report)
	hcode, _, answers, billed, _ := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if hcode != http.StatusOK {
		t.Fatalf("usage: code %d", hcode)
	}
	if answers[orders[0].SandboxID].Verdict != "continue" {
		t.Fatalf("answer = %+v", answers[orders[0].SandboxID])
	}
	if len(billed) != 3 {
		t.Fatalf("billed items = %+v", billed)
	}
}
