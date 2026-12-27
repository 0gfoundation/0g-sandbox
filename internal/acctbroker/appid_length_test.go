package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestAProvidersNameIsAtMostSixtyFourCharacters(t *testing.T) {
	owner := common.HexToAddress("0x" + strings.Repeat("44", 20))
	f := newE2Fixture(t)
	f.app(t, "prov-1", owner)
	key, _ := crypto.GenerateKey()
	for _, id := range []string{strings.Repeat("f", 64), strings.Repeat("f", 65)} {
		f.res.signers[id] = crypto.PubkeyToAddress(key.PublicKey)
		f.keys[id] = key
	}
	if code, _ := f.post(t, strings.Repeat("f", 64), "https://p.example"); code != http.StatusOK {
		t.Fatalf("a name of sixty-four characters: %d", code)
	}
	if code, _ := f.post(t, strings.Repeat("f", 65), "https://p.example"); code != http.StatusBadRequest {
		t.Fatalf("a name of sixty-five characters: %d", code)
	}
}

func TestAnOldProviderWithTooLongNameTakesNoNewCreates(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	long := strings.Repeat("g", 65)
	now := f.br.Now().Unix()
	if err := f.store.UpsertListing(context.Background(), &Listing{AppID: long,
		URL:           f.srv1.URL,
		Owner:         strings.ToLower(f.ownerAddr.Hex()),
		State:         ListingListed,
		BrokerAppID:   "broker-1",
		FirstListedAt: now - 3600,
		CreatedAt:     now,
		UpdatedAt:     now,
		Rate:          appauth.Rate{CPUKSecMicros: 50, MemGBKSecMicros: 50, DiskGBKMinMicros: 50}}); err != nil {
		t.Fatal(err)
	}
	letIn(t, f.store, long, strings.ToLower(f.ownerAddr.Hex()), now-1)
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), long, []SnapshotSize{
		{Name: "agentdna-base", ImageHash: "sha256:" + strings.Repeat("a", 64), CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateOrder(context.Background(),
		openOrder("ord-long", long, "sbx-long", "acc-1", "pr-1", f.addr)); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr, Serve: true, RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}

	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = long
	}), nil)
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	if code != http.StatusServiceUnavailable {
		t.Fatalf("a create at a provider with too long a name: %d %s", code, body)
	}
	b6WantTried(t, parsed, []map[string]any{{"provider_app_id": long, "error": "provider_not_listed"}})

	report := map[string]any{
		"window_start": now - 60,
		"window_end":   now,
		"items": []map[string]any{
			{"sandbox_id": "sbx-long", "order_id": "ord-long", "account_id": "acc-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	}
	raw, _ := json.Marshal(report)
	ansCode, _, answers, _, err := f.br.HandleUsage(context.Background(), long, raw)
	if err != nil || ansCode != http.StatusOK {
		t.Fatalf("what runs at the long-named provider goes on: %d %v", ansCode, err)
	}
	if a := answers["sbx-long"]; a.Verdict != "continue" {
		t.Fatalf("the running sandbox was answered %+v", a)
	}
}
