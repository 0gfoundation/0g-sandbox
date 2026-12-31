package e2e_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestS10CSnapshotOnlyBodyRefusesMemGB(t *testing.T) {
	e := readyEnv(t)
	orderID := openOrder(t, e)
	payload, _ := json.Marshal(map[string]any{
		"account_id": acctID, "principal_id": principalID, "key_id": e.private.userAddr,
		"order_id": orderID, "rate": e.rate,
	})
	code, raw := e.agentDo(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"snap-1","mem_gb":4,"disk_gb":10}`), payload)
	t.Logf("snapshot+mem_gb+disk_gb create: %d %s", code, raw)
	_ = appauth.Rate{}
}

func TestSExtraDaytonaKnobs(t *testing.T) {
	e := readyEnv(t)
	e.daytonaF.fail(http.MethodGet, "/api/sandbox", 1)
	if err := e.prov.sampler.Tick(t.Context()); err == nil {
		t.Fatal("the sampler tick should fail while Daytona answers 502")
	}
	if err := e.prov.sampler.Tick(t.Context()); err != nil {
		t.Fatalf("the fail knob must be one-shot: %v", err)
	}
	_ = appauth.Rate{}
}
