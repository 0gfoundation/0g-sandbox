package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

var ar1Image = "sha256:" + strings.Repeat("ab", 32)
var ar1OtherImage = "sha256:" + strings.Repeat("cd", 32)

func ar1Snaps(entries ...map[string]any) string {
	raw, _ := json.Marshal(entries)
	return string(raw)
}

func ar1Snap(name, image string, cpu int64) map[string]any {
	return map[string]any{"name": name, "state": "active", "cpu": cpu, "mem": 4, "disk": 10, "image_hash": image}
}

func ar1Create(t *testing.T, f *userFixture, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(body)
	code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	var parsed map[string]any
	json.Unmarshal(resp, &parsed)
	forwarded, _ := f.prov2.lastCreateBody.Load().(string)
	return code, parsed, forwarded
}

func ar1ForwardedSnapshot(t *testing.T, p *fakeProviderServer) string {
	t.Helper()
	raw, _ := p.lastCreateBody.Load().(string)
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("forwarded body: %v (%s)", err, raw)
	}
	name, _ := got["snapshot"].(string)
	return name
}

func ar1ForwardedSnapshotBody(t *testing.T, p *fakeProviderServer) string {
	t.Helper()
	raw, _ := p.lastCreateBody.Load().(string)
	return raw
}

func TestAR1ImageHashFormatIsRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, bad := range []string{"", "sha256:short", "sha256:" + strings.Repeat("AB", 32),
		strings.Repeat("ab", 64), "sha256:" + strings.Repeat("ab", 63), "md5:" + strings.Repeat("ab", 32)} {
		code, parsed, _ := ar1Create(t, f, map[string]any{"snapshot": "agentdna-base", "image_hash": bad})
		if code != http.StatusBadRequest {
			t.Fatalf("image_hash %q: code %d", bad, code)
		}
		if parsed["field"] != "image_hash" {
			t.Fatalf("image_hash %q: field %v body %v", bad, parsed["field"], parsed)
		}
	}
}

func TestAR1NonStringImageHashIsRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := ar1Create(t, f, map[string]any{"snapshot": "agentdna-base", "image_hash": 17})
	if code != http.StatusBadRequest || parsed["field"] != "image_hash" {
		t.Fatalf("numeric image_hash: code %d body %v", code, parsed)
	}
}

func TestAR1CreateNeedsSnapshotOrImageHash(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed, _ := ar1Create(t, f, map[string]any{"name": "agent-1"})
	if code != http.StatusBadRequest {
		t.Fatalf("create without snapshot or image: code %d body %v", code, parsed)
	}
}

func TestAR1EachProviderGetsItsOwnSnapshotName(t *testing.T) {
	f := newUserFixture(t)
	f.prov1.snapshots.Store(ar1Snaps(ar1Snap("alpha", ar1Image, 2)))
	f.prov2.snapshots.Store(ar1Snaps(ar1Snap("beta", ar1Image, 2)))
	f.addListings()
	f.prov1.failMode = "rate_mismatch"
	f.prov1.failN.Store(1)
	code, parsed, _ := ar1Create(t, f, map[string]any{"image_hash": ar1Image, "name": "agent-1"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	if parsed["provider_app_id"] != "prov-2" {
		t.Fatalf("provider = %v", parsed["provider_app_id"])
	}
	if got := ar1ForwardedSnapshot(t, f.prov1); got != "alpha" {
		t.Fatalf("prov-1 got snapshot %q", got)
	}
	if got := ar1ForwardedSnapshot(t, f.prov2); got != "beta" {
		t.Fatalf("prov-2 got snapshot %q", got)
	}
}

func TestAR1ForwardedBodyCarriesNoImageHash(t *testing.T) {
	f := newUserFixture(t)
	f.prov1.snapshots.Store(ar1Snaps(ar1Snap("alpha", ar1Image, 2)))
	f.prov2.snapshots.Store(ar1Snaps(ar1Snap("beta", ar1Image, 2)))
	f.addListings()
	code, _, _ := ar1Create(t, f, map[string]any{"image_hash": ar1Image, "name": "agent-1"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d", code)
	}
	forwarded := ar1ForwardedSnapshotBody(t, f.prov1)
	var got map[string]any
	if err := json.Unmarshal([]byte(forwarded), &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["image_hash"]; ok {
		t.Fatalf("image_hash went to the provider: %s", forwarded)
	}
	if got["name"] != "agent-1" {
		t.Fatalf("user field lost: %s", forwarded)
	}
}

func TestAR1ThreeSnapshotsOfTheImagePickCheapestThenFirstName(t *testing.T) {
	f := newUserFixture(t)
	f.prov1.snapshots.Store(ar1Snaps(ar1Snap("s-a", ar1Image, 8), ar1Snap("s-c", ar1Image, 2), ar1Snap("s-b", ar1Image, 2)))
	f.prov2.snapshots.Store(`[]`)
	f.addListings()
	code, parsed, _ := ar1Create(t, f, map[string]any{"image_hash": ar1Image})
	if code != http.StatusOK || parsed["provider_app_id"] != "prov-1" {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].CPU != 2 {
		t.Fatalf("order = %+v", orders)
	}
	if got := ar1ForwardedSnapshot(t, f.prov1); got != "s-b" {
		t.Fatalf("picked snapshot %q, want s-b", got)
	}
}

func TestAR1SnapshotAndImageHashMustFitTogether(t *testing.T) {
	f := newUserFixture(t)
	f.prov1.snapshots.Store(ar1Snaps(ar1Snap("agentdna-base", ar1OtherImage, 2)))
	f.prov2.snapshots.Store(ar1Snaps(ar1Snap("agentdna-base", ar1OtherImage, 2)))
	f.addListings()
	code, parsed, _ := ar1Create(t, f, map[string]any{"snapshot": "agentdna-base", "image_hash": ar1Image})
	if code != http.StatusConflict || parsed["error"] != "no_provider" {
		t.Fatalf("mismatched pair: code %d body %v", code, parsed)
	}
	counts, _ := parsed["excluded"].(map[string]any)
	if counts["snapshot"] != float64(2) {
		t.Fatalf("excluded = %v", counts)
	}
}

func TestAR1ProviderWithoutHashNeverFitsAnImageWish(t *testing.T) {
	f := newUserFixture(t)
	f.prov1.snapshots.Store(defaultProviderSnapshots)
	f.prov2.snapshots.Store(ar1Snaps(ar1Snap("beta", ar1Image, 2)))
	f.addListings()
	code, parsed, _ := ar1Create(t, f, map[string]any{"image_hash": ar1Image})
	if code != http.StatusOK || parsed["provider_app_id"] != "prov-2" {
		t.Fatalf("create: code %d body %v", code, parsed)
	}

	f2 := newUserFixture(t)
	f2.prov1.snapshots.Store(defaultProviderSnapshots)
	f2.prov2.snapshots.Store(defaultProviderSnapshots)
	f2.addListings()
	code2, parsed2, _ := ar1Create(t, f2, map[string]any{"image_hash": ar1Image})
	if code2 != http.StatusConflict || parsed2["error"] != "no_provider" {
		t.Fatalf("no hash anywhere: code %d body %v", code2, parsed2)
	}
	counts, _ := parsed2["excluded"].(map[string]any)
	if counts["snapshot"] != float64(2) {
		t.Fatalf("excluded = %v", counts)
	}
}

type ar1Gateway struct {
	mu     chan struct{}
	bodies []string
	err    error
	answer string
}

func (g *ar1Gateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	if method == http.MethodDelete {
		return http.StatusOK, []byte(`{}`), nil
	}
	g.bodies = append(g.bodies, string(body))
	if g.err != nil && len(g.bodies) == 1 {
		return 0, nil, g.err
	}
	return http.StatusOK, []byte(g.answer), nil
}

func TestAR1ReaperRepeatsTheUnansweredCreateWithItsOwnName(t *testing.T) {
	f := newUserFixture(t)
	f.prov1.snapshots.Store(ar1Snaps(ar1Snap("alpha", ar1OtherImage, 2)))
	f.prov2.snapshots.Store(ar1Snaps(ar1Snap("beta", ar1Image, 2)))
	f.addListings()
	gw := &ar1Gateway{err: errors.New("deadline exceeded"),
		answer: `{"id":"sbx-repeated","cpu":2,"memory":4,"disk":10}`}
	f.br.ProviderGateway = gw
	body, _ := json.Marshal(map[string]any{"image_hash": ar1Image})
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", body, nil)
	if code != http.StatusGatewayTimeout {
		t.Fatalf("unanswered create: code %d", code)
	}
	if len(gw.bodies) != 1 {
		t.Fatalf("the broker moved on after an unanswered create: %d tries", len(gw.bodies))
	}
	var got map[string]any
	json.Unmarshal([]byte(gw.bodies[0]), &got)
	if got["snapshot"] != "beta" {
		t.Fatalf("stored forward names %v", got["snapshot"])
	}
	later := f.br.Now().Add(reaperQuietAfter + time.Minute)
	f.br.Now = func() time.Time { return later }
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(gw.bodies) != 2 {
		t.Fatalf("the reaper did not repeat the create: %d tries", len(gw.bodies))
	}
	json.Unmarshal([]byte(gw.bodies[1]), &got)
	if got["snapshot"] != "beta" {
		t.Fatalf("the reaper repeated snapshot %v", got["snapshot"])
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders = %+v", orders)
	}
	deletes, _ := f.store.DueProviderDeletes(context.Background(), farFuture)
	if len(deletes) != 1 || deletes[0].SandboxID != "sbx-repeated" {
		t.Fatalf("deletes = %+v", deletes)
	}
}

func TestAR1CandidatesOfTwoHundredProvidersTakeTwoQueriesAndMilliseconds(t *testing.T) {
	f := newUserFixture(t)
	now := f.br.Now()
	base := appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}
	for i := 0; i < 200; i++ {
		appID := fmt.Sprintf("prov-%03d", i)
		l := &Listing{AppID: appID, URL: f.srv1.URL, Registry: f.br.Registry, ChainID: f.br.ChainID,
			Owner: strings.ToLower(f.ownerAddr.Hex()), Nonce: appID, ExpiresAt: now.Add(time.Hour).Unix(),
			State: ListingListed, Rate: base, BrokerAppID: "broker-1",
			FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		snaps := []SnapshotSize{}
		for j := 0; j < 20; j++ {
			snaps = append(snaps, SnapshotSize{Name: fmt.Sprintf("snap-%02d", j), State: "active",
				CPU: 2, MemGB: 4, DiskGB: 10, ImageHash: ar1OtherImage})
		}
		snaps[3].ImageHash = ar1Image
		if _, err := f.store.ReplaceProviderSnapshots(context.Background(), appID, snaps); err != nil {
			t.Fatal(err)
		}
	}
	f.store.QueryCountReset()
	snaps, err := f.store.AllProviderSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	req := createRequest{ImageHash: ar1Image}
	cands, _, _ := f.br.candidates(context.Background(), req, snaps)
	if len(cands) != 200 {
		t.Fatalf("candidates = %d", len(cands))
	}
	if n := f.store.QueryCount(); n != 2 {
		t.Fatalf("queries = %d", n)
	}
	choose := func() error {
		f.br.candidates(context.Background(), req, snaps)
		return nil
	}
	if took := fastestOf(t, 10, choose); took > 20*time.Millisecond*busyMachine*raceSlowdown {
		t.Fatalf("choosing took %s", took)
	}
}
