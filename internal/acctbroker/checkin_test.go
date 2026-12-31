package acctbroker

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"crypto/ecdsa"
	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
)

const e2ComposeHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type e2Code struct {
	err     error
	running appcode.Running
	per     map[string]appcode.Running
}

func (c *e2Code) RunningCode(ctx context.Context, appID string) (appcode.Running, error) {
	if c.err != nil {
		return appcode.Running{}, c.err
	}
	if r, ok := c.per[appID]; ok {
		return r, nil
	}
	return c.running, nil
}

func e2ApprovedList(t *testing.T) *appcode.List {
	t.Helper()
	raw := `{"releases":[{"name":"provider 0.6.0","compose_hash":"` + e2ComposeHash +
		`","images":{"sandbox":"sha256:` + strings.Repeat("b", 64) + `"}}]}`
	l, err := appcode.ParseList([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

type e2Registry struct {
	owners map[string]common.Address
	errs   map[string]error
	dial   func()
	calls  atomic.Int64
}

func (f *e2Registry) AppOwner(ctx context.Context, appID string) (common.Address, error) {
	f.calls.Add(1)
	if f.dial != nil {
		f.dial()
	}
	if err, ok := f.errs[appID]; ok {
		return common.Address{}, err
	}
	return f.owners[appID], nil
}

type e2Fixture struct {
	t      *testing.T
	store  *SQLiteStore
	br     *Broker
	res    *fakeResolver
	owners *e2Registry
	info   *fakeInfo
	code   *e2Code
	keys   map[string]*ecdsa.PrivateKey
	nonMu  sync.Mutex
	nonN   int
}

func (f *e2Fixture) wired(t *testing.T, appID string, setRow bool) *ecdsa.PrivateKey {
	t.Helper()
	owner := common.HexToAddress("0x" + strings.Repeat("22", 20))
	key := f.app(t, appID, owner)
	url := "https://" + appID + ".example"
	f.info.infos[url] = goodInfo()
	if setRow {
		l := &Listing{AppID: appID,
			URL:         url,
			Owner:       strings.ToLower(owner.Hex()),
			BrokerAppID: "broker-1",
			Rate:        goodInfo().Rate,
			CreatedAt:   1,
			UpdatedAt:   1}
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		letIn(t, f.store, appID, strings.ToLower(owner.Hex()), 1)
	}
	return key
}

func (f *e2Fixture) post(t *testing.T, appID, url string, opts ...func(*http.Request)) (int, map[string]any) {
	t.Helper()
	return f.postRaw(t, appID, []byte(`{"url":`+strconv.Quote(url)+`}`), opts...)
}

func goodInfo() *ProviderInfo {
	return &ProviderInfo{BrokerAppID: "broker-1",
		Rate:   appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		Payout: "0xpayout", Region: "eu-west"}
}

func TestCheckinStrangerWaitsPending(t *testing.T) {
	f := newE2Fixture(t)
	app := "stranger-a"
	f.wired(t, app, false)
	url := "https://" + app + ".example"
	code, body := f.post(t, app, url)
	if code != http.StatusOK {
		t.Fatalf("code %d %v", code, body)
	}
	if body["app_id"] != app || body["state"] != string(ListingPending) {
		t.Fatalf("answer %v", body)
	}
	l, err := f.store.GetListing(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	if l.URL != url {
		t.Fatalf("url %q, want %q", l.URL, url)
	}
	if l.LastCheckinAt == 0 {
		t.Fatal("the check-in time was not written")
	}
	if l.Code != "provider 0.6.0" || !l.CodeApproved {
		t.Fatalf("code %q approved=%v", l.Code, l.CodeApproved)
	}
	if l.Payout != "0xpayout" || l.Region != "eu-west" {
		t.Fatalf("payout %q region %q", l.Payout, l.Region)
	}
}

func TestCheckinListedProviderAnswersListed(t *testing.T) {
	f := newE2Fixture(t)
	f.wired(t, "prov-1", true)
	code, body := f.post(t, "prov-1", "https://prov-1.example")
	if code != http.StatusOK {
		t.Fatalf("code %d %v", code, body)
	}
	if body["state"] != string(ListingListed) {
		t.Fatalf("answer %v", body)
	}
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil || time.Now().Unix()-l.LastCheckinAt > 5 {
		t.Fatalf("the check-in was kept as of %d, %v", l.LastCheckinAt, err)
	}
}

func TestCheckinRefusesBadSignaturesAndBodies(t *testing.T) {
	f := newE2Fixture(t)
	f.wired(t, "prov-1", true)

	wrongKey, _ := crypto.GenerateKey()
	raw := []byte(`{"url":"https://prov-1.example"}`)
	headers, _ := appauth.SignWithNonce(wrongKey, "prov-1", "broker-1", http.MethodPost, "/v1/checkin", raw, nil, time.Now(), fmt.Sprintf("%032x", 1))
	req, _ := http.NewRequest(http.MethodPost, "/v1/checkin", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong signer: %d", rec.Code)
	}

	headers, _ = appauth.SignWithNonce(f.keys["prov-1"], "prov-1", "broker-2", http.MethodPost, "/v1/checkin", raw, nil, time.Now(), fmt.Sprintf("%032x", 2))
	req, _ = http.NewRequest(http.MethodPost, "/v1/checkin", strings.NewReader(string(raw)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec = httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong audience: %d", rec.Code)
	}

	headers, _ = appauth.SignWithNonce(f.keys["prov-1"], "prov-1", "broker-1", http.MethodPost, "/v1/checkin", raw, nil, time.Now(), fmt.Sprintf("%032x", 3))
	for i := 0; i < 2; i++ {
		req, _ = http.NewRequest(http.MethodPost, "/v1/checkin", strings.NewReader(string(raw)))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec = httptest.NewRecorder()
		f.br.Handler().ServeHTTP(rec, req)
		want := http.StatusOK
		if i == 1 {
			want = http.StatusUnauthorized
		}
		if rec.Code != want {
			t.Fatalf("used nonce (try %d): %d, want %d", i, rec.Code, want)
		}
	}
}

func (f *e2Fixture) app(t *testing.T, appID string, owner common.Address) *ecdsa.PrivateKey {
	t.Helper()
	key, _ := crypto.GenerateKey()
	addr := crypto.PubkeyToAddress(key.PublicKey)
	f.res.signers[appID] = addr
	f.keys[appID] = key
	f.owners.owners[appID] = owner
	return key
}

func (f *e2Fixture) postRaw(t *testing.T, appID string, body []byte, opts ...func(*http.Request)) (int, map[string]any) {
	t.Helper()
	key, known := f.keys[appID]
	if !known {
		key, _ = crypto.GenerateKey()
		f.keys[appID] = key
	}
	f.nonMu.Lock()
	f.nonN++
	nonce := fmt.Sprintf("%032x", f.nonN)
	f.nonMu.Unlock()
	headers, err := appauth.SignWithNonce(key, appID, "broker-1", http.MethodPost, "/v1/checkin", body, nil, time.Now(), nonce)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/checkin", strings.NewReader(string(body)))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, opt := range opts {
		opt(req)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	var parsed map[string]any
	json.Unmarshal(rec.Body.Bytes(), &parsed)
	return rec.Code, parsed
}

func TestCheckinTableOfRefusals(t *testing.T) {
	owner := common.HexToAddress("0x" + strings.Repeat("44", 20))
	f := newE2Fixture(t)
	f.app(t, "prov-1", owner)
	key, _ := crypto.GenerateKey()
	badIDs := []string{"app/" + strings.Repeat("x", 120), strings.Repeat("x", 129), "", "a b"}
	for _, bad := range badIDs {
		f.res.signers[bad] = crypto.PubkeyToAddress(key.PublicKey)
		f.keys[bad] = key
	}

	if code, _ := f.post(t, "prov-1", "https://prov-1.example", func(r *http.Request) {
		r.Header.Set("X-Wallet-Address", "0x"+strings.Repeat("55", 20))
	}); code != http.StatusBadRequest {
		t.Fatalf("both kinds of headers: %d", code)
	}
	if code, _ := f.post(t, "prov-1", "http://prov-1.example"); code != http.StatusBadRequest {
		t.Fatalf("plain http: %d", code)
	}
	if code, _ := f.post(t, "prov-1", "https://10.0.0.1:8443"); code != http.StatusBadRequest {
		t.Fatalf("private address: %d", code)
	}
	if code, _ := f.postRaw(t, "prov-1", []byte(`{"url":"https://prov-1.example","extra":1}`)); code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", code)
	}

	long := strings.Repeat("a", 4096-len(`{"url":"https://.example"}`)-2)
	if code, _ := f.post(t, "prov-1", "https://"+long+".example"); code != http.StatusOK {
		t.Fatalf("4 KiB body: %d", code)
	}
	wide := strings.Repeat("a", 4097)
	if code, _ := f.post(t, "prov-1", "https://"+wide+".example"); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("one byte more: %d", code)
	}

	for _, bad := range badIDs {
		if code, _ := f.post(t, bad, "https://x.example"); code != http.StatusBadRequest {
			t.Fatalf("app id %q: %d", bad, code)
		}
	}
}

func TestCheckinRefusedStrangerWithoutLookupTwice(t *testing.T) {
	f := newE2Fixture(t)
	f.app(t, "gone", common.HexToAddress("0x"+strings.Repeat("66", 20)))
	f.owners.errs["gone"] = fmt.Errorf("%w: no such app", ErrAppNotVerified)
	if code, _ := f.post(t, "gone", "https://gone.example"); code != http.StatusUnauthorized {
		t.Fatalf("unknown app: %d", code)
	}
	if f.owners.calls.Load() != 1 {
		t.Fatalf("the registry was asked %d times", f.owners.calls.Load())
	}
	if code, _ := f.post(t, "gone", "https://gone.example"); code != http.StatusUnauthorized {
		t.Fatalf("second refusal: %d", code)
	}
	if f.owners.calls.Load() != 1 {
		t.Fatalf("the refusal of the last minute must be given again without a lookup; calls=%d", f.owners.calls.Load())
	}
}

func TestCheckinBusyWhenFourStrangerLookupsHang(t *testing.T) {
	f := newE2Fixture(t)
	block := make(chan struct{})
	f.owners.dial = func() { <-block }
	for i := 0; i < 5; i++ {
		f.wired(t, "hang-"+strconv.Itoa(i), false)
	}
	answers := make(chan int, 5)
	for i := 0; i < 5; i++ {
		app := "hang-" + strconv.Itoa(i)
		go func() {
			code, _ := f.post(t, app, "https://"+app+".example")
			answers <- code
		}()
	}
	var codes []int
	sawBusy := false
	deadline := time.After(15 * time.Second)
	for len(codes) < 5 {
		select {
		case c := <-answers:
			codes = append(codes, c)
			if c == http.StatusTooManyRequests {
				sawBusy = true
				close(block)
			}
		case <-deadline:
			t.Fatalf("only %d of five strangers answered (busy=%v)", len(codes), sawBusy)
		}
	}
	busy := 0
	for _, c := range codes {
		if c == http.StatusTooManyRequests {
			busy++
		}
	}
	if busy != 1 {
		t.Fatalf("exactly one answer must be 429 busy, got %v", codes)
	}
}

func TestCheckinTenStrangersAtOnce(t *testing.T) {
	f := newE2Fixture(t)
	for i := range 10 {
		f.wired(t, "many-"+strconv.Itoa(i), false)
	}
	codes := make(chan int, 10)
	for i := range 10 {
		app := "many-" + strconv.Itoa(i)
		go func() {
			code, _ := f.post(t, app, "https://"+app+".example")
			codes <- code
		}()
	}
	for range 10 {
		if code := <-codes; code != http.StatusOK {
			t.Errorf("a stranger was answered with %d", code)
		}
	}
	rows, err := f.store.query(context.Background(), `SELECT COUNT(*) FROM listings`)
	if err != nil {
		t.Fatal(err)
	}
	var count int64
	rows.Next()
	rows.Scan(&count)
	rows.Close()
	if count != 10 {
		t.Fatalf("%d rows, want 10", count)
	}
}

func (f *e2Fixture) openOrderOn(provider string) {
	o := openOrder("ord-"+provider, provider, "sbx-"+provider, "acc-1", "pr-1", "key-1")
	o.CreatedAt, o.UpdatedAt, o.OpenedAt = 1, 1, 1
	if err := f.store.CreateOrder(context.Background(), o); err != nil {
		f.t.Fatal(err)
	}
}

func TestCheckinKeepsOnly200NeverAdmitted(t *testing.T) {
	f := newE2Fixture(t)
	ctx := context.Background()
	for i := 0; i < 200; i++ {
		app := "fill-" + strconv.Itoa(i)
		l := &Listing{AppID: app,
			URL:           "https://" + app + ".example",
			Owner:         "0xowner",
			State:         ListingPending,
			Admission:     AdmissionPending,
			CreatedAt:     int64(i),
			UpdatedAt:     int64(i),
			LastCheckinAt: int64(i)}
		if err := f.store.UpsertListing(ctx, l); err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.ReplaceProviderSnapshots(ctx, app, []SnapshotSize{{Name: "small", CPU: 1, MemGB: 1, DiskGB: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	f.openOrderOn("fill-0")
	f.wired(t, "new-stranger", false)
	if code, _ := f.post(t, "new-stranger", "https://new-stranger.example"); code != http.StatusOK {
		t.Fatal(code)
	}
	if _, err := f.store.GetListing(ctx, "fill-1"); err == nil {
		t.Fatal("the never-admitted row silent longest without open orders did not give way")
	}
	if _, err := f.store.GetListing(ctx, "fill-0"); err != nil {
		t.Fatal("a row with open orders was dropped")
	}
	if _, err := f.store.GetListing(ctx, "new-stranger"); err != nil {
		t.Fatal("the new row was not written")
	}
	rows, err := f.store.query(ctx, `SELECT provider_app_id FROM provider_snapshots WHERE provider_app_id='fill-1'`)
	if err != nil {
		t.Fatal(err)
	}
	had := rows.Next()
	rows.Close()
	if had {
		t.Fatal("the evicted row kept its snapshots")
	}
}

func TestCheckinKeepsTheOldUrlWhileASandboxRuns(t *testing.T) {
	f := newE2Fixture(t)
	f.wired(t, "prov-1", true)
	f.openOrderOn("prov-1")
	if code, body := f.post(t, "prov-1", "https://attacker.example"); code != http.StatusOK {
		t.Fatalf("code %d %v", code, body)
	}
	fresh, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.URL != "https://prov-1.example" {
		t.Fatalf("the url was taken over without an answer from /api/info: %q", fresh.URL)
	}
	if fresh.State != ListingListed {
		t.Fatalf("state %s", fresh.State)
	}
}

func e2RunningGood() appcode.Running {
	return appcode.Running{Nodes: []appcode.Node{{
		Signer: "node-1",
		Starts: []appcode.Start{{
			At: 1, Result: "success", Proven: true, ComposeHash: e2ComposeHash,
			Images: map[string]string{"sandbox": "sha256:" + strings.Repeat("b", 64)},
		}},
	}}}
}

func newE2Fixture(t *testing.T) *e2Fixture {
	t.Helper()
	store := openTestStore(t)
	res := &fakeResolver{signers: map[string]common.Address{}, lease: 10 * time.Minute}
	owners := &e2Registry{owners: map[string]common.Address{}, errs: map[string]error{}}
	info := &fakeInfo{infos: map[string]*ProviderInfo{}}
	code := &e2Code{running: e2RunningGood()}
	f := &e2Fixture{t: t, store: store, res: res, owners: owners, info: info, code: code,
		keys: map[string]*ecdsa.PrivateKey{}}
	br := &Broker{Store: store,
		AppID:       "broker-1",
		Resolver:    res,
		OwnerReader: owners,
		InfoClient:  info,
		Accounts:    &httpStubAccount{},
		Now:         time.Now,
		Approved:    e2ApprovedList(t),
		CodeReader:  code}
	br.SetNonces(NewAppNonceStore(store), NewUserNonceStore(store))
	f.br = br
	return f
}

func TestCheckinsInARowAreCheckedOnce(t *testing.T) {
	f := newE2Fixture(t)
	var now atomic.Int64
	now.Store(time.Now().Unix())
	f.br.Now = func() time.Time { return time.Unix(now.Load(), 0) }
	f.br.checkinRest = 20 * time.Second
	f.wired(t, "prov-1", false)
	var readings atomic.Int64
	f.br.CodeReader = codeReaderFunc(func() (appcode.Running, error) {
		readings.Add(1)
		return e2RunningGood(), nil
	})
	asked := func(url string) int64 {
		t.Helper()
		before := readings.Load()
		if code, body := f.post(t, "prov-1", url); code != http.StatusOK || body["state"] != "pending" {
			t.Fatalf("%d %v", code, body)
		}
		return readings.Load() - before
	}
	if n := asked("https://prov-1.example"); n != 1 {
		t.Fatalf("the first check-in: %d readings", n)
	}
	now.Add(19)
	if n := asked("https://prov-1.example"); n != 0 {
		t.Errorf("19 s later: %d readings", n)
	}
	if n := asked("https://prov-1b.example"); n != 1 {
		t.Errorf("with another address: %d readings", n)
	}
	now.Add(20)
	if n := asked("https://prov-1.example"); n != 1 {
		t.Errorf("20 s after the last check: %d readings", n)
	}
}

func TestACheckinThatIsNotCheckedDoesNotReadALongReading(t *testing.T) {
	f := newE2Fixture(t)
	f.br.checkinRest = 20 * time.Second
	f.wired(t, "prov-1", false)
	if code, body := f.post(t, "prov-1", "https://prov-1.example"); code != http.StatusOK {
		t.Fatalf("%d %v", code, body)
	}
	if _, err := f.store.exec(context.Background(), `UPDATE listings SET running_code='not json'`); err != nil {
		t.Fatal(err)
	}
	if code, body := f.post(t, "prov-1", "https://prov-1.example"); code != http.StatusOK || body["state"] != "pending" {
		t.Fatalf("a second later: %d %v", code, body)
	}
}

func TestARefusalNobodyWaitedForLeavesAWarning(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	ctx, hangUp := context.WithCancel(context.Background())
	hangUp()
	f.br.noteReportRefusal(ctx, "prov-1", http.StatusServiceUnavailable, errLookupTimedOut)
	if got := logs.FilterMessageSnippet("refused").Len(); got != 1 {
		t.Fatalf("a provider that hung up before its answer left %d warnings, want 1", got)
	}
}
