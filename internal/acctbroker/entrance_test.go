package acctbroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
)

type countedBody struct{ left, read int }

func (c *countedBody) Read(p []byte) (int, error) {
	if c.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), c.left)
	for i := range p[:n] {
		p[i] = ' '
	}
	c.left -= n
	c.read += n
	return n, nil
}

func (c *countedBody) Close() error { return nil }

func TestNoBodyIsReadBeforeTheSignature(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.SetNonces(NewAppNonceStore(f.store), NewUserNonceStore(f.store))
	for _, c := range []struct {
		method, path string
		size         int
		appID        string
	}{
		{"POST", "/v1/usage", 4 << 20, "prov-1"},
		{"POST", "/v1/usage", 4 << 20, "nobody"},
		{"POST", "/v1/checkin", 64 << 10, "prov-1"},
		{"POST", "/v1/checkin", 64 << 10, "nobody"},
		{"POST", "/api/sandbox", 256 << 10, ""},
		{"POST", "/api/sandbox/x/start", 64 << 10, ""},
		{"POST", "/api/toolbox/x/toolbox/files/upload", 8 << 20, ""},
		{"GET", "/v1/account", 64 << 10, ""},
		{"POST", "/v1/admin/providers/x/stop", 4 << 10, ""},
	} {
		body := &countedBody{left: c.size}
		req := httptest.NewRequest(c.method, c.path, body)
		if c.appID != "" {
			req.Header.Set(appauth.AppIDHeader, c.appID)
			req.Header.Set(appauth.MessageHeader, "e30=")
			req.Header.Set(appauth.SignatureHeader, "00")
		} else {
			req.Header.Set("X-Wallet-Address", "0x1111111111111111111111111111111111111111")
			req.Header.Set("X-Signed-Message", "e30=")
			req.Header.Set("X-Wallet-Signature", "00")
		}
		rec := httptest.NewRecorder()
		f.br.Handler().ServeHTTP(rec, req)
		if rec.Code < 400 || body.read > 0 {
			t.Errorf("%s %s for %q: status %d after %d bytes of the body", c.method, c.path, c.appID, rec.Code, body.read)
		}
	}
}

func allocated(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) >> 20
}

func TestWhatAReportCostsIsBounded(t *testing.T) {
	zeros := append([]byte(`{"window_start":0,"window_end":60,"items":[0`), bytes.Repeat([]byte(",0"), (usageBodyLimit-60)/2)...)
	zeros = append(zeros, "]}"...)
	if mib := allocated(func() {
		if isEmptyReport(zeros) {
			t.Error("a report of zeros counts as an empty one")
		}
	}); mib > 1 {
		t.Errorf("asking whether 4 MiB of zeros are empty took %d MiB", mib)
	}
	if mib := allocated(func() {
		var report UsageReport
		if strictDecode(zeros, &report) == nil {
			t.Error("a report of zeros was read")
		}
	}); mib > 32 {
		t.Errorf("reading 4 MiB of zeros took %d MiB", mib)
	}
	most := `{"window_start":0,"window_end":60,"items":[{}` + strings.Repeat(",{}", maxReportItems-1)
	var report UsageReport
	if err := strictDecode([]byte(most+"]}"), &report); err != nil || len(report.Items) != maxReportItems {
		t.Errorf("a report of %d items: %d read, %v", maxReportItems, len(report.Items), err)
	}
	if strictDecode([]byte(most+",{}]}"), &report) == nil {
		t.Errorf("a report of more than %d items was read", maxReportItems)
	}
	if strictDecode([]byte(`{"window_start":0,"window_end":60,"items":[{"sandbox":"typo"}]}`), &report) == nil {
		t.Error("an item with an unknown field was read")
	}
}

func TestIsEmptyReport(t *testing.T) {
	for body, want := range map[string]bool{
		`{}`:                          true,
		`{"items":null}`:              true,
		`{"items":[]}`:                true,
		`{"items": [ ] }`:             true,
		`{"items":[0]}`:               false,
		`{"items":[{}]}`:              false,
		`{"items":{}}`:                false,
		`{"items":"[]"}`:              false,
		`{"items":[{}],"items":[]}`:   false,
		`{"items":[],"Items":[{}]}`:   false,
		`{"items":[`:                  false,
		``:                            false,
		`{"window_start":60,"x":[1]}`: true,
	} {
		if got := isEmptyReport([]byte(body)); got != want {
			t.Errorf("%s: %v", body, got)
		}
	}
}

func TestASignedReportThatIsTooLargeIs413AndCounts(t *testing.T) {
	f := newE2Fixture(t)
	key := f.wired(t, "prov-1", true)
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.neverAdmitted() {
		t.Fatal("the fixture's provider was never let in")
	}
	body := bytes.Repeat([]byte(" "), usageBodyLimit+1)
	hdr, err := appauth.Sign(key, "prov-1", f.br.AppID, http.MethodPost, "/v1/usage", body, nil, f.br.Now())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/usage", bytes.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %d", rec.Code)
	}
	f.br.reportRefusalMu.Lock()
	defer f.br.reportRefusalMu.Unlock()
	if f.br.reportRefusalStreak["prov-1"] != 1 {
		t.Fatalf("a provider whose reports are too large is not noticed: %v", f.br.reportRefusalStreak)
	}
}

type scanSaysNo struct {
	calls atomic.Int64
	err   error
}

func (r *scanSaysNo) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	r.calls.Add(1)
	return common.Address{}, nil, time.Time{}, r.err
}

func TestAnAppTheScanHasNotVerifiedIsRememberedForAMinute(t *testing.T) {
	f := newE2Fixture(t)
	now := time.Now()
	f.br.Now = func() time.Time { return now }
	f.app(t, "registered", common.HexToAddress("0x"+strings.Repeat("66", 20)))
	scan := &scanSaysNo{err: fmt.Errorf("%w: the scan has not verified it", ErrAppNotVerified)}
	f.br.Resolver = scan
	for i := 0; i < 5; i++ {
		if code, _ := f.post(t, "registered", "https://registered.example"); code != http.StatusUnauthorized {
			t.Fatalf("an app that is not verified: %d", code)
		}
	}
	if n := scan.calls.Load(); n != 1 {
		t.Fatalf("five check-ins within a minute asked the scan %d times", n)
	}
	now = now.Add(strangerRefusalTTL)
	f.post(t, "registered", "https://registered.example")
	if n := scan.calls.Load(); n != 2 {
		t.Fatalf("after a minute the scan was asked %d times in all, 2 expected", n)
	}
}

func TestAScanThatDoesNotAnswerIsNotARefusal(t *testing.T) {
	f := newE2Fixture(t)
	f.app(t, "registered", common.HexToAddress("0x"+strings.Repeat("66", 20)))
	scan := &scanSaysNo{err: errors.New("no answer")}
	f.br.Resolver = scan
	now := time.Now()
	f.br.Now = func() time.Time { return now }
	for i := 0; i < 2; i++ {
		if code, _ := f.post(t, "registered", "https://registered.example"); code != http.StatusServiceUnavailable {
			t.Fatalf("a scan that does not answer: %d", code)
		}
	}
	if n := scan.calls.Load(); n != 1 {
		t.Fatalf("the second check-in within five seconds asked the scan again: %d", n)
	}
	now = now.Add(5 * time.Second)
	if code, _ := f.post(t, "registered", "https://registered.example"); code != http.StatusServiceUnavailable {
		t.Fatalf("a scan that does not answer after the rest: %d", code)
	}
	if n := scan.calls.Load(); n != 2 {
		t.Fatalf("the scan was asked %d times in all, 2 expected", n)
	}
}

func TestABadSignatureIsNotRememberedAgainstTheApp(t *testing.T) {
	f := newE2Fixture(t)
	f.wired(t, "honest", false)
	bad := func(r *http.Request) { r.Header.Set(appauth.SignatureHeader, strings.Repeat("11", 65)) }
	if code, _ := f.post(t, "honest", "https://honest.example", bad); code != http.StatusUnauthorized {
		t.Fatalf("a bad signature: %d", code)
	}
	if code, body := f.post(t, "honest", "https://honest.example"); code != http.StatusOK {
		t.Fatalf("somebody's bad signature locks the app out: %d %v", code, body)
	}
}

func TestEqualPricesComeInRandomOrder(t *testing.T) {
	f := newUserFixture(t)
	ctx := context.Background()
	ids := []string{"prov-a", "prov-b", "prov-c", "prov-d", "prov-e"}
	snaps := map[string]map[string]SnapshotSize{}
	for i, id := range append(ids, "cheap", "dear") {
		price := map[int]int64{5: 50, 6: 200}[i]
		if price == 0 {
			price = 100
		}
		l := &Listing{AppID: id,
			URL:   "https://" + id + ".example",
			Owner: "0x1111111111111111111111111111111111111111",
			Rate:  appauth.Rate{CPUKSecMicros: price, MemGBKSecMicros: price, DiskGBKMinMicros: price},
			State: ListingListed}
		if err := f.store.UpsertListing(ctx, l); err != nil {
			t.Fatal(err)
		}
		snaps[id] = map[string]SnapshotSize{"s": {Name: "s", State: "active", CPU: 1, MemGB: 1, DiskGB: 1}}
	}
	second := map[string]int{}
	const n = 2000
	for i := 0; i < n; i++ {
		cands, _, err := f.br.candidates(ctx, createRequest{Snapshot: "s"}, snaps)
		if err != nil || len(cands) != 7 {
			t.Fatalf("%d candidates, %v", len(cands), err)
		}
		if cands[0].AppID != "cheap" || cands[6].AppID != "dear" {
			t.Fatalf("first %s, last %s", cands[0].AppID, cands[6].AppID)
		}
		second[cands[1].AppID]++
	}
	for _, id := range ids {
		if got := second[id]; got < n/10 || got > 3*n/10 {
			t.Errorf("%s leads the five equal prices in %d of %d creates, about %d expected", id, got, n, n/5)
		}
	}
}

func TestALimitThatIsNullIsRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	for _, name := range []string{"provider_app_id", "size", "image_hash", "regions", "providers", "max_hourly_micros", "max_rate", "sealed_only"} {
		code, resp := f.call(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"agentdna-base","`+name+`":null}`), nil)
		var got map[string]any
		json.Unmarshal(resp, &got)
		if code != http.StatusBadRequest || got["field"] != name {
			t.Errorf("%s:null: %d %s", name, code, resp)
		}
	}
}

type noListings struct{ Store }

func (noListings) ListBriefListings(context.Context) ([]Listing, error) {
	return nil, errors.New("the disk is gone")
}

func TestAStoreThatFailsIsNotAMissingProvider(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.br.Store = noListings{f.store}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"agentdna-base"}`), nil); code != http.StatusInternalServerError {
		t.Fatalf("%d %s", code, body)
	}
}

func TestOnlyAPostStarts(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	ctx := context.Background()
	order := &Order{ID: "ord-start", ProviderAppID: "prov-1", AccountID: "acc-1", PrincipalID: "pr-other", KeyID: "key-other",
		CPU: 1, MemGB: 1, DiskGB: 1, Rate: f.prov1.rate, State: OrderPlacing, CreatedAt: f.br.Now().Unix(), UpdatedAt: f.br.Now().Unix()}
	if err := f.store.PlaceOrder(ctx, order, 0, 0, []byte("{}"), []byte("{}"), KeyState{}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetOrderOpen(ctx, order.ID, "start", 1, 1, 1, f.prov1.rate, f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	before, _ := f.store.GetOrder(ctx, order.ID)
	f.call(t, http.MethodGet, "/api/sandbox/start", nil, nil)
	after, err := f.store.GetOrder(ctx, order.ID)
	if err != nil || after.KeyID != before.KeyID || after.StartedAt != before.StartedAt {
		t.Fatalf("a look at a sandbox whose id is \"start\" started it: %+v, %v", after, err)
	}
}

func TestEveryAnswerSaysItIsJSON(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	do := func(method, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		for k, v := range f.signUserReq(t, method, path, body, f.key) {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		f.br.Handler().ServeHTTP(rec, req)
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("%s %s: %d with Content-Type %q", method, path, rec.Code, ct)
		}
		return rec
	}
	created := do(http.MethodPost, "/api/sandbox", []byte(`{"snapshot":"agentdna-base"}`))
	var sandbox struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &sandbox); err != nil || sandbox.ID == "" {
		t.Fatalf("create: %d %s", created.Code, created.Body)
	}
	do(http.MethodGet, "/api/sandbox/"+sandbox.ID, nil)
	do(http.MethodPost, "/api/sandbox/"+sandbox.ID+"/stop", nil)
	do(http.MethodDelete, "/api/sandbox/"+sandbox.ID, nil)
	do(http.MethodGet, "/api/sandbox/"+sandbox.ID, nil)
}
