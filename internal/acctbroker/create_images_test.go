package acctbroker

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"crypto/ecdsa"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
)

func ar2Store(t *testing.T, f *userFixture) map[string]*fakeProviderServer {
	t.Helper()
	resolver, err := appauth.NewStaticResolver("broker-1=" + f.br.SignerAddress.Hex())
	if err != nil {
		t.Fatal(err)
	}
	now := f.br.Now()
	provided := map[string]*fakeProviderServer{}
	for _, p := range ar2Providers {
		prov := &fakeProviderServer{appID: p.id, rate: appauth.Rate{CPUKSecMicros: p.cpuRate, MemGBKSecMicros: 100, DiskGBKMinMicros: 100}}
		prov.snapshots.Store(`[{"name":"gang","state":"active","cpu":2,"mem":4,"disk":10}]`)
		srv := httptest.NewServer(testProviderHandler(prov, resolver, newTestNonceStore(), t))
		t.Cleanup(srv.Close)
		provided[p.id] = prov
		l := &Listing{AppID: p.id,
			URL:           srv.URL,
			Owner:         strings.ToLower(f.ownerAddr.Hex()),
			State:         p.state,
			Rate:          prov.rate,
			SealedOnly:    p.sealed,
			Region:        p.region,
			BrokerAppID:   "broker-1",
			FirstListedAt: now.Unix() - 3600,
			CreatedAt:     now.Unix(),
			UpdatedAt:     now.Unix()}
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		snaps := []SnapshotSize{{Name: "gang", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}
		if _, err := f.store.ReplaceProviderSnapshots(context.Background(), p.id, snaps); err != nil {
			t.Fatal(err)
		}
	}
	return provided
}

func n1Cost10(t *testing.T, rate appauth.Rate) int64 {
	t.Helper()
	cost, ok := checkedPrecheckCost(2, 4, 10, &rate)
	if !ok {
		t.Fatal("the test sandbox's ten minutes do not compute")
	}
	return cost
}

func n1Call(t *testing.T, f *userFixture, key *ecdsa.PrivateKey, method, path string, body []byte) (int, []byte) {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	hdr := f.signUserReq(t, method, path, body, key)
	return f.call(t, method, path, body, hdr)
}

func n1RestWindow(t *testing.T, f *userFixture, provider, sandbox string, windowStart int64) {
	t.Helper()
	n1Window(t, f, provider, sandbox, windowStart, 0)
}

func (f *httpUsageFixture) postRaw(raw []byte) int {
	f.t.Helper()
	f.nonceSeq++
	headers, err := appauth.SignWithNonce(f.provKey, "prov-1", "broker-1", http.MethodPost, "/v1/usage", raw, nil, f.br.Now(), fmt.Sprintf("%032x", f.nonceSeq))
	if err != nil {
		f.t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/usage", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptestRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func n1Window(t *testing.T, f *userFixture, provider, sandbox string, windowStart, runSecs int64) {
	t.Helper()
	row := windowRow{SandboxID: sandbox, WindowStart: windowStart,
		ItemJSON: []byte(`{}`), AnswerJSON: []byte(`{"verdict":"continue"}`), AccountItems: []byte(`[]`), RunSecs: runSecs}
	if _, err := f.store.InsertUsageWindowsBatch(context.Background(), provider, []windowRow{row}); err != nil {
		t.Fatal(err)
	}
}

func ar2CheckRow(t *testing.T, parsed map[string]any, want map[string]float64, providers int) {
	t.Helper()
	counts, _ := parsed["excluded"].(map[string]any)
	if counts == nil {
		t.Fatalf("no excluded map: %v", parsed)
	}
	for _, key := range []string{"not_listed", "sealed", "sealed_only", "regions", "providers", "max_rate", "snapshot", "max_hourly"} {
		if _, ok := counts[key]; !ok {
			t.Fatalf("excluded has no %q: %v", key, counts)
		}
	}
	sum := float64(0)
	for name, raw := range counts {
		v, _ := raw.(float64)
		if w, named := want[name]; named {
			if w != v {
				t.Fatalf("excluded[%q] = %v, want %v (whole map %v)", name, raw, w, counts)
			}
		} else if v != 0 {
			t.Fatalf("excluded[%q] = %v, want 0 (whole map %v)", name, raw, counts)
		}
		sum += v
	}
	if int(sum) != providers {
		t.Fatalf("excluded sums to %d, want %d: %v", int(sum), providers, counts)
	}
}

func n1AddSecondKey(t *testing.T, f *userFixture) *ecdsa.PrivateKey {
	t.Helper()
	priv, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	addr := strings.ToLower(crypto.PubkeyToAddress(priv.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-1/"+addr] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	return priv
}

func r7bRefreshedRates(t *testing.T, f *r7bListingsFixture) map[string]int64 {
	t.Helper()
	return r7bRefreshedRatesAfter(t, f, 1)
}

func llProv(t *testing.T, f *userFixture, appID string) *fakeProviderServer {
	t.Helper()
	if appID == "prov-1" {
		return f.prov1
	}
	return f.prov2
}

func n1OpenOrder(t *testing.T, f *userFixture, id, sandbox, principal, key string) {
	t.Helper()
	o := &Order{ID: id, ProviderAppID: "prov-1", SandboxID: sandbox, AccountID: "acc-1",
		PrincipalID: principal, KeyID: key, CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		State: OrderOpen, CreatedAt: 1799990000, UpdatedAt: 1799990000, OpenedAt: 1799990000}
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		t.Fatal(err)
	}
}

func r7bRefreshedRatesAfter(t *testing.T, f *r7bListingsFixture, passes int) map[string]int64 {
	t.Helper()
	for i := 0; i < passes; i++ {
		if err := f.br.RefreshListings(context.Background()); err != nil {
			t.Fatalf("RefreshListings returned %v", err)
		}
	}
	out := map[string]int64{}
	for _, appID := range []string{"prov-a", "prov-b", "prov-c"} {
		l, err := f.store.GetListing(context.Background(), appID)
		if err != nil {
			t.Fatal(err)
		}
		out[appID] = l.Rate.CPUKSecMicros
		out[appID+"_state"] = int64(0)
		if l.State == ListingSuspended {
			out[appID+"_state"] = 1
		}
	}
	return out
}

func n1SandboxIDs(t *testing.T, f *userFixture) []string {
	t.Helper()
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, o := range orders {
		if o.SandboxID != "" {
			out = append(out, o.SandboxID)
		}
	}
	return out
}

func n1Insufficient(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("body is not json: %s", body)
	}
	if parsed["error"] != "insufficient_balance" {
		t.Fatalf("body = %s", body)
	}
	return parsed
}

func logFieldEquals(entry observer.LoggedEntry, key, want string) bool {
	for _, f := range entry.Context {
		if f.Key == key && f.Interface == want {
			return true
		}
		if f.Key == key && f.String == want {
			return true
		}
	}
	return false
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

type accountInterrupted struct {
	*stubAccount
	during func()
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

func TestAR2SealedOnlyRefusesOtherTypes(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, bad := range []any{"yes", 1, []bool{true}} {
		code, parsed := ar2Create(t, f, map[string]any{"snapshot": "agentdna-base", "sealed_only": bad})
		if code != http.StatusBadRequest || parsed["field"] != "sealed_only" {
			t.Fatalf("sealed_only %v: code %d body %v", bad, code, parsed)
		}
	}
}

func TestAR2RegionsAreRefusedWhenEmptyOrUnknown(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	for _, bad := range []any{[]string{}, []string{"eu-west", "narnia"}, "eu-west", []string{""}} {
		code, parsed := ar2Create(t, f, map[string]any{"snapshot": "agentdna-base", "regions": bad})
		if code != http.StatusBadRequest || parsed["field"] != "regions" {
			t.Fatalf("regions %v: code %d body %v", bad, code, parsed)
		}
	}
}

func TestAR2KnownWishesAreAccepted(t *testing.T) {
	f := newUserFixture(t)
	ar2Store(t, f)
	for _, good := range []map[string]any{
		{"snapshot": "gang"},
		{"snapshot": "gang", "sealed": true, "regions": []string{"eu-west"}},
		{"snapshot": "gang", "regions": []string{"eu-west", "eu-central"}, "sealed": true, "sealed_only": true},
		{"snapshot": "gang", "sealed_only": false},
	} {
		code, parsed := ar2Create(t, f, good)
		if code != http.StatusOK {
			t.Fatalf("wish %v: code %d body %v", good["regions"], code, parsed)
		}
	}
}

func TestAR2SealedOnlyWishRoutesToSealedProviders(t *testing.T) {
	f := newUserFixture(t)
	ar2Store(t, f)
	code, parsed := ar2Create(t, f, map[string]any{"sealed": true, "sealed_only": true, "snapshot": "gang"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	if parsed["provider_app_id"] != "p2" {
		t.Fatalf("provider = %v", parsed["provider_app_id"])
	}
}

func TestAR2RegionWishRoutesToProvidersThatClaimIt(t *testing.T) {
	f := newUserFixture(t)
	ar2Store(t, f)
	code, parsed := ar2Create(t, f, map[string]any{"regions": []string{"eu-central"}, "snapshot": "gang"})
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	if parsed["provider_app_id"] != "p5" {
		t.Fatalf("provider = %v", parsed["provider_app_id"])
	}
}

func TestAR3RightHashIsAccepted(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3CertEnv(ar3Image))
	code, parsed := ar3SealedCreate(t, f, true)
	if code != http.StatusOK {
		t.Fatalf("create: code %d body %v", code, parsed)
	}
	env, _ := parsed["env"].(map[string]any)
	if env == nil || env["SANDBOX_SEAL_ATTESTATION"] == "" {
		t.Fatalf("certificate lost: %v", parsed)
	}
}

func TestAR3WrongHashIsRefusedAndDeleted(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3CertEnv(ar3WrongImage))
	code, parsed := ar3SealedCreate(t, f, false)
	if code != http.StatusConflict {
		t.Fatalf("wrong hash: code %d body %v", code, parsed)
	}
	if parsed["order"] != ar3Image || parsed["sandbox"] != ar3WrongImage {
		t.Fatalf("mismatch body = %v", parsed)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 || orders[0].State != OrderAbandoned {
		t.Fatalf("orders = %+v", orders)
	}
	deletes, err := f.store.DueProviderDeletes(context.Background(), farFuture)
	if err != nil {
		t.Fatal(err)
	}
	if len(deletes) != 1 || deletes[0].SandboxID == "" {
		t.Fatalf("the mismatching sandbox is not queued for deletion: %+v", deletes)
	}
	if f.prov1.deletes.Load() != 0 {
		t.Fatalf("the check sent the delete itself: %d", f.prov1.deletes.Load())
	}
	if err := f.br.ProcessProviderDeletes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.prov1.deletes.Load() != 1 {
		t.Fatalf("mismatch delete not sent by the queue: %d", f.prov1.deletes.Load())
	}
}

func TestAR3NoCertificateWithAnImageWishIsRefused(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	code, parsed := ar3SealedCreate(t, f, true)
	if code != http.StatusConflict {
		t.Fatalf("no certificate, image wish: code %d body %v", code, parsed)
	}
	if parsed["error"] != "image_mismatch" || parsed["sandbox"] != "" || parsed["order"] != ar3Image {
		t.Fatalf("mismatch body = %v", parsed)
	}
}

func TestAR3NoCertificateWithoutAnImageWishStillSucceeds(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	code, _ := ar3SealedCreate(t, f, false)
	if code != http.StatusOK {
		t.Fatalf("no certificate, no image wish: code %d", code)
	}
}

func TestAR3CertificateThatIsNotJSONIsRefusedWithAnImageWish(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.prov1.answerEnv.Store(ar3BadCertEnv())
	code, parsed := ar3SealedCreate(t, f, true)
	if code != http.StatusConflict || parsed["error"] != "image_mismatch" {
		t.Fatalf("bad certificate: code %d body %v", code, parsed)
	}
	if parsed["sandbox"] != "" || parsed["order"] != ar3Image {
		t.Fatalf("mismatch body = %v", parsed)
	}
}

func TestAR3ProviderWithoutAdvertisedHashIsNotChecked(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerEnv.Store(ar3CertEnv(ar3WrongImage))
	code, parsed := ar3SealedCreate(t, f, false)
	if code != http.StatusOK {
		t.Fatalf("no advertised hash: code %d body %v", code, parsed)
	}
}

func TestAR3UnsealedCreateDoesNotNeedACertificate(t *testing.T) {
	f := newUserFixture(t)
	ar3ImageProvider(t, f)
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	raw, _ := json.Marshal(map[string]any{"snapshot": "agentdna-base", "image_hash": ar3Image, "provider_app_id": "prov-1"})
	code, _ := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
	if code != http.StatusOK {
		t.Fatalf("unsealed create: code %d", code)
	}
}

func TestB8SealedCreateAnswersOnlyTheContainerKeyCertificate(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerEnv.Store(b8AnswerEnv)
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	code, parsed, resp := b8Create(t, f, map[string]any{"snapshot": "agentdna-base", "sealed": true, "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("sealed create: code %d body %s", code, resp)
	}
	env, ok := parsed["env"].(map[string]any)
	if !ok || len(env) != 1 || env["SANDBOX_SEAL_ATTESTATION"] != "b8-cert-value" {
		t.Fatalf("the sealed create answer must carry only the container key certificate: %s", resp)
	}
	b8AssertValuesAbsent(t, f, logs, "sealed create", resp)
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	gCode, gResp := f.call(t, http.MethodGet, "/api/sandbox/"+sbx, nil, nil)
	if gCode != http.StatusOK {
		t.Fatalf("get: code %d body %s", gCode, gResp)
	}
	var gParsed map[string]any
	json.Unmarshal(gResp, &gParsed)
	if _, has := gParsed["env"]; has {
		t.Fatalf("a get answer must not carry env: %s", gResp)
	}
	lCode, lResp := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if lCode != http.StatusOK {
		t.Fatalf("list: code %d body %s", lCode, lResp)
	}
	if strings.Contains(string(lResp), "b8-cert-value") || strings.Contains(string(lResp), `"env"`) {
		t.Fatalf("the list answer must not carry env: %s", lResp)
	}
}

func TestB8CertificateThatIsNotAStringIsDropped(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.prov1.answerEnv.Store(`{"SANDBOX_SEAL_ATTESTATION":42,"API_KEY":"b8-api-key-value"}`)
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	code, parsed, resp := b8Create(t, f, map[string]any{"snapshot": "agentdna-base", "sealed": true, "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("sealed create with a non-string certificate: code %d body %s", code, resp)
	}
	if _, has := parsed["env"]; has {
		t.Fatalf("a certificate that is not a string must be dropped: %s", resp)
	}
	b8AssertValuesAbsent(t, f, logs, "non-string certificate", resp)
}

func TestB8SealedCreateWithoutACertificateWarnsOnce(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	code, parsed, resp := b8Create(t, f, map[string]any{"snapshot": "agentdna-base", "sealed": true, "provider_app_id": "prov-1"})
	if code != http.StatusOK {
		t.Fatalf("sealed create without a certificate must still succeed: code %d body %s", code, resp)
	}
	if _, has := parsed["env"]; has {
		t.Fatalf("no certificate, no env: %s", resp)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	warns := []observer.LoggedEntry{}
	for _, e := range logs.All() {
		if e.Level == zap.WarnLevel {
			warns = append(warns, e)
		}
	}
	matching := 0
	for _, e := range warns {
		if strings.Contains(e.Message, "certificate") && logFieldEquals(e, "provider", "prov-1") && logFieldEquals(e, "order", orders[0].ID) {
			matching++
		}
	}
	if matching != 1 {
		t.Fatalf("want one warning naming the provider and the order, got %d in %+v", matching, warns)
	}
}

func TestD3AnEndlessSnapshotAnswerFailsTheCall(t *testing.T) {
	var read atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/snapshots" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		d3Endless(w)
	}))
	defer srv.Close()
	info := &HTTPInfoClient{Client: newD3Client(&read)}
	_, err := info.FetchSnapshots(context.Background(), srv.URL, nil)
	if err == nil {
		t.Fatal("an endless snapshot answer was accepted")
	}
	if n := read.Load(); n > 8*1024*1024+1 {
		t.Fatalf("the endless snapshot answer read %d bytes, want no more than the limit", n)
	}
}
