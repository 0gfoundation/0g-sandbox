package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

func ar4Get(t *testing.T, f *userFixture) (int, map[string]any) {
	t.Helper()
	code, body := f.call(t, http.MethodGet, "/v1/account", nil, nil)
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	return code, parsed
}

func ar4OpenOrder(id, provider, sbx string) *Order {
	at := int64(1800000000 - 7200)
	return &Order{ID: id, ProviderAppID: provider, SandboxID: sbx, AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1",
		CPU: 2, MemGB: 4, DiskGB: 10,
		Rate:  appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		State: OrderOpen, CreatedAt: at, UpdatedAt: at, OpenedAt: at}
}

type ar4Gateway struct {
	mu    sync.Mutex
	calls map[string]int
	lists map[string]string
}

func (g *ar4Gateway) Forward(ctx context.Context, l *Listing, method, pathAndQuery string, body, payload []byte) (int, []byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.calls == nil {
		g.calls = map[string]int{}
	}
	g.calls[l.AppID]++
	if method == http.MethodGet && pathAndQuery == "/api/sandbox" {
		if answer, ok := g.lists[l.AppID]; ok && answer != "down" {
			return http.StatusOK, []byte(answer), nil
		}
		return 0, nil, context.DeadlineExceeded
	}
	return http.StatusOK, []byte(`{}`), nil
}

func TestAR4EmptyAccountSeesNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	if parsed["account_id"] != "acc-1" || parsed["principal_id"] != "pr-1" || parsed["key_id"] != f.addr {
		t.Fatalf("identity = %v", parsed)
	}
	if parsed["serve"] != true || parsed["reason"] != "" {
		t.Fatalf("verdict = %v %v", parsed["serve"], parsed["reason"])
	}
	if parsed["left_micros"] != float64(1_000_000_000) {
		t.Fatalf("left = %v", parsed["left_micros"])
	}
	if parsed["open_orders"] != float64(0) || parsed["running_hourly_micros"] != float64(0) {
		t.Fatalf("orders = %v running = %v", parsed["open_orders"], parsed["running_hourly_micros"])
	}
	spend, _ := parsed["spent"].(map[string]any)
	if spend == nil || spend["today_micros"] != float64(0) || spend["month_micros"] != float64(0) {
		t.Fatalf("spent = %v", parsed["spent"])
	}
	sandboxes, _ := parsed["sandboxes"].([]any)
	if len(sandboxes) != 0 {
		t.Fatalf("sandboxes = %v", parsed["sandboxes"])
	}
	if _, ok := parsed["key_expires_at"]; !ok {
		t.Fatalf("no key_expires_at: %v", parsed)
	}
}

func TestAR4ProviderThatDoesNotAnswerCostsItsOwnSandboxesUnknown(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if err := f.store.CreateOrder(context.Background(), ar4OpenOrder("ord-a", "prov-1", "sbx-1")); err != nil {
		t.Fatal(err)
	}
	if err := f.store.CreateOrder(context.Background(), ar4OpenOrder("ord-b", "prov-2", "sbx-2")); err != nil {
		t.Fatal(err)
	}
	gw := &ar4Gateway{lists: map[string]string{
		"prov-1": `[{"id":"sbx-1","name":"one","state":"started","labels":{"a":"b"}}]`,
		"prov-2": "down",
	}}
	f.br.ProviderGateway = gw
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	sandboxes, _ := parsed["sandboxes"].([]any)
	if len(sandboxes) != 2 {
		t.Fatalf("sandboxes = %v", parsed["sandboxes"])
	}
	states := map[string]string{}
	for _, entry := range sandboxes {
		sb, _ := entry.(map[string]any)
		states[fmt.Sprint(sb["id"])] = fmt.Sprint(sb["state"])
	}
	if states["sbx-1"] != "started" {
		t.Fatalf("prov-1's sandbox = %v", states)
	}
	if states["sbx-2"] != "unknown" {
		t.Fatalf("prov-2's sandbox = %v", states)
	}
	for _, entry := range sandboxes {
		sb, _ := entry.(map[string]any)
		if sb["id"] == "sbx-1" && (sb["provider_app_id"] != "prov-1" || sb["cpu"] != float64(2)) {
			t.Fatalf("sandbox entry = %v", sb)
		}
	}
}

func TestAR4RunningHourlyCountsOnlyWhatIsNotAtRest(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	now := f.br.Now().Unix()
	running := ar4OpenOrder("ord-run", "prov-1", "sbx-run")
	running.StartedAt = now - 600
	atRest := ar4OpenOrder("ord-rest", "prov-1", "sbx-rest")
	atRest.StartedAt = now - 7000
	for _, o := range []*Order{running, atRest} {
		if err := f.store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.InsertUsageWindow(context.Background(), "prov-1", "sbx-run", now-60,
		[]byte(`{}`), nil, []byte(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE usage_windows SET run_secs=60 WHERE sandbox_id='sbx-run'`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.InsertUsageWindow(context.Background(), "prov-1", "sbx-rest", now-60,
		[]byte(`{}`), nil, []byte(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE usage_windows SET run_secs=0 WHERE sandbox_id='sbx-rest'`); err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = &ar4Gateway{}
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	hourly := appauth.HourlyCost(2, 4, 10, &appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100})
	if parsed["running_hourly_micros"] != float64(hourly) {
		t.Fatalf("running = %v, want %d", parsed["running_hourly_micros"], hourly)
	}
	if parsed["open_orders"] != float64(2) {
		t.Fatalf("open orders = %v", parsed["open_orders"])
	}
}

func TestAR4LeftIsNullWithoutARemainder(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}}
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d", code)
	}
	if parsed["left_micros"] != nil {
		t.Fatalf("left = %v", parsed["left_micros"])
	}
}

func TestAR4VerdictNoNamesItsReason(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: false, Reason: "low_balance"}
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	if parsed["serve"] != false || parsed["reason"] != "low_balance" {
		t.Fatalf("verdict = %v %v", parsed["serve"], parsed["reason"])
	}
}

func TestAR4AnotherPrincipalsKeyOfTheSameAccount(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	second := newSecondKey(t, f)
	hdr := f.signUserReq(t, http.MethodGet, "/v1/account", nil, second.priv)
	code, body := f.call(t, http.MethodGet, "/v1/account", nil, hdr)
	var parsed map[string]any
	json.Unmarshal(body, &parsed)
	if code != http.StatusOK {
		t.Fatalf("second principal: code %d body %s", code, body)
	}
	if parsed["principal_id"] != "pr-second" || parsed["key_id"] != second.addr {
		t.Fatalf("identity = %v", parsed)
	}
}

func TestAR4UnusableKeyIsRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	key := f.accounts.keys[f.addr]
	key.Products = []string{"wallet"}
	f.accounts.keys[f.addr] = key
	code, parsed := ar4Get(t, f)
	if code != http.StatusForbidden || parsed["error"] != "key_not_usable" {
		t.Fatalf("unusable key: code %d body %v", code, parsed)
	}
}

func TestAR4AccountServiceDownIs503(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.accounts.failFor.Store(1)
	code, parsed := ar4Get(t, f)
	if code != http.StatusServiceUnavailable || parsed["error"] != "account_unavailable" {
		t.Fatalf("account down: code %d body %v", code, parsed)
	}
}

func TestAR4SpentTodayAndThisMonth(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	now := f.br.Now().UTC()
	today := now.Format("2006-01-02")
	firstOfMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	if _, err := f.store.db.Exec(`INSERT INTO account_spend (account_id,day,micros) VALUES
		('acc-1',?,3005),('acc-1',?,700),('acc-2',?,100)`,
		today, firstOfMonth+"05", firstOfMonth); err != nil {
		t.Fatal(err)
	}
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d", code)
	}
	spend, _ := parsed["spent"].(map[string]any)
	if spend["today_micros"] != float64(3005) {
		t.Fatalf("today = %v (want 3005)", spend["today_micros"])
	}
	if spend["month_micros"] != float64(3705) {
		t.Fatalf("month = %v (want 3705)", spend["month_micros"])
	}
}

func TestAR4SixQueriesAndFiftyMillisAtScale(t *testing.T) {
	f := newUserFixture(t)
	now := f.br.Now()
	for p := 0; p < 200; p++ {
		appID := fmt.Sprintf("q-%03d", p)
		l := &Listing{AppID: appID, URL: "https://" + appID + ".example", Registry: f.br.Registry, ChainID: f.br.ChainID,
			Owner: strings.ToLower(f.ownerAddr.Hex()), Nonce: appID, ExpiresAt: now.Add(time.Hour).Unix(),
			State: ListingListed, Rate: appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			BrokerAppID: "broker-1", FirstListedAt: now.Unix() - 3600, CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
		if err := f.store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 100; i++ {
		o := ar4OpenOrder(fmt.Sprintf("ord-q-%03d", i), fmt.Sprintf("q-%03d", i), fmt.Sprintf("sbx-q-%03d", i))
		if err := f.store.CreateOrder(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	base := now.UTC()
	first := time.Date(base.Year(), base.Month(), 1, 0, 0, 0, 0, time.UTC)
	for d := 0; d < 90; d++ {
		day := first.AddDate(0, 0, d)
		if day.After(base) {
			break
		}
		if _, err := f.store.db.Exec(`INSERT INTO account_spend (account_id,day,micros) VALUES ('acc-1',?,100)`,
			day.Format("2006-01-02")); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-1", PrincipalID: "pr-1", KeyID: "key-1", Serve: true, RefreshedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	f.br.ProviderGateway = &ar4Gateway{}
	f.store.QueryCountReset()
	code, parsed := ar4Get(t, f)
	if code != http.StatusOK {
		t.Fatalf("account view: code %d body %v", code, parsed)
	}
	if queries := f.store.QueryCount(); queries > 6 {
		t.Fatalf("queries = %d, budget 6", queries)
	}
	again := func() error {
		if code, body := ar4Get(t, f); code != http.StatusOK {
			return fmt.Errorf("account view: code %d body %v", code, body)
		}
		return nil
	}
	if took := fastestOf(t, 10, again); took > 50*time.Millisecond*busyMachine*raceSlowdown {
		t.Fatalf("the answer took %s (the providers answered at once)", took)
	}
	sandboxes, _ := parsed["sandboxes"].([]any)
	if len(sandboxes) != 100 {
		t.Fatalf("sandboxes = %d", len(sandboxes))
	}
	if spend, _ := parsed["spent"].(map[string]any); spend["month_micros"] == nil {
		t.Fatalf("no month spend: %v", parsed["spent"])
	}
}

type ar4SecondKey struct {
	priv *ecdsa.PrivateKey
	addr string
}

var ar4SecondKeyCache *ecdsa.PrivateKey

func newSecondKey(t *testing.T, f *userFixture) *ar4SecondKey {
	t.Helper()
	if ar4SecondKeyCache == nil {
		k, _ := crypto.GenerateKey()
		ar4SecondKeyCache = k
	}
	priv := ar4SecondKeyCache
	addr := strings.ToLower(crypto.PubkeyToAddress(priv.PublicKey).Hex())
	f.accounts.keys[addr] = Key{AccountID: "acc-1", PrincipalID: "pr-second", KeyID: addr, Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-1/pr-second/"+addr] = Verdict{Serve: true,
		Scopes: []Scope{{Kind: "account", ID: "acc-1", LeftMicros: left(1_000_000_000)}}}
	return &ar4SecondKey{priv: priv, addr: addr}
}
