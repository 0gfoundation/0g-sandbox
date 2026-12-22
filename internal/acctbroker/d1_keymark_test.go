package acctbroker

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func d1CreateStarted(t *testing.T, f *userFixture) (string, string) {
	t.Helper()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 1 {
		t.Fatalf("orders: %+v", orders)
	}
	key := orders[0].KeyID
	if err := f.store.SetKeyUsable(context.Background(), key, false, f.br.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	c, _ := f.call(t, http.MethodPost, "/api/sandbox/"+orders[0].SandboxID+"/start", nil, nil)
	if c != http.StatusForbidden {
		t.Fatalf("start with a suspended key: %d, want 403", c)
	}
	return orders[0].SandboxID, key
}

func TestD1ASuspensionEventLiftsTheKeyMark(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	sbx, key := d1CreateStarted(t, f)
	ev := AccountEvent{Type: "suspension", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: key}
	if err := f.br.applyFeedEvent(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if unusable, err := f.store.KeyUnusable(context.Background(), key); err != nil || unusable {
		t.Fatalf("a suspension event that lifts the key left it unusable (err=%v)", err)
	}
	c, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
	if c != http.StatusOK {
		t.Fatalf("start after a lifting suspension event: %d, want 200", c)
	}
}

func TestD1TheFiveMinuteRefreshLiftsTheKeyMarkWithNoEvent(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	_, key := d1CreateStarted(t, f)
	now := f.br.Now().Unix()
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{
		AccountID: "acc-1", PrincipalID: "pr-1", KeyID: key, Serve: true, RefreshedAt: now - 3600}); err != nil {
		t.Fatal(err)
	}
	br := &Broker{Store: f.store, AppID: "broker-1", ChainID: 16602, Registry: f.br.Registry,
		Accounts: f.accounts, Now: f.br.Now}
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if unusable, err := f.store.KeyUnusable(context.Background(), key); err != nil || unusable {
		t.Fatalf("the five-minute refresh left a suspended key unusable (err=%v)", err)
	}
}

func TestD1AKeyEventWithTheKeyRestoredLiftsTheMark(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	_, key := d1CreateStarted(t, f)
	ev := AccountEvent{Type: "key", KeyID: key}
	if err := f.br.applyFeedEvent(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if unusable, err := f.store.KeyUnusable(context.Background(), key); err != nil || unusable {
		t.Fatalf("a key event that names the restored key left it unusable (err=%v)", err)
	}
}

type d1SlowAccount struct {
	stubAccount
}

func TestD1AnOlderUsableReadFinishingLastCannotUndoTheNewerUnusable(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	sbx, key := d1CreateStarted(t, f)
	firstErr := f.store.SetKeyUsable(context.Background(), key, false, f.br.Now().Unix()+10)
	if firstErr != nil {
		t.Fatal(firstErr)
	}
	olderErr := f.store.SetKeyUsable(context.Background(), key, true, f.br.Now().Unix())
	if olderErr != nil {
		t.Fatal(olderErr)
	}
	unusable, err := f.store.KeyUnusable(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if !unusable {
		t.Fatal("an older usable read beginning first finished last and undid the newer unusable mark")
	}
	c, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
	if c != http.StatusForbidden {
		t.Fatalf("start after the stale usable read: %d, want 403", c)
	}
}

func TestD1AnUnknownKeyCountsAsUnusableAndAnswers403(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.br.Accounts = d1UnknownKeyAccount{}
	path := "/api/sandbox"
	body := createBody(f, nil)
	req, _ := http.NewRequest(http.MethodPost, path, nil)
	for k, v := range f.signUserReq(t, http.MethodPost, path, body, f.key) {
		req.Header.Set(k, v)
	}
	rec := httptestRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("auth with a key the account service does not know: %d, want 403", rec.Code)
	}
}

type d1UnknownKeyAccount struct{}

func (d1UnknownKeyAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	return Key{}, ErrKeyUnknown
}
func (d1UnknownKeyAccount) Verdict(ctx context.Context, accountID, principalID, keyID string) (Verdict, error) {
	return Verdict{}, errors.New("no")
}
func (d1UnknownKeyAccount) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	return nil, nil, nil
}
func (d1UnknownKeyAccount) Feed(ctx context.Context, cursor string) ([]AccountEvent, string, error) {
	return nil, "", nil
}
func (d1UnknownKeyAccount) ReclaimCheck(ctx context.Context, accountID string) (bool, error) {
	return false, nil
}
