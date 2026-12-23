package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

func d1SuspendThenMark(t *testing.T, f *userFixture) *Order {
	t.Helper()
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	k := f.accounts.keys[f.addr]
	k.Suspended = true
	f.accounts.keys[f.addr] = k
	sCode, _ := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if sCode != http.StatusForbidden {
		t.Fatalf("a suspended key must be refused: %d", sCode)
	}
	unusable, err := f.store.KeyUnusable(context.Background(), f.addr)
	if err != nil {
		t.Fatal(err)
	}
	if !unusable {
		t.Fatal("a refused key must carry the unusable mark")
	}
	k.Suspended = false
	f.accounts.keys[f.addr] = k
	return &orders[0]
}

func d1UsageVerdict(t *testing.T, f *userFixture, order *Order, at time.Time) string {
	t.Helper()
	body := map[string]any{
		"window_start": at.Unix() - 60,
		"window_end":   at.Unix(),
		"items": []map[string]any{{"sandbox_id": order.SandboxID, "order_id": order.ID, "account_id": "acc-1",
			"cpu": order.CPU, "mem_gb": order.MemGB, "disk_gb": order.DiskGB, "run_secs": 45, "present": true, "closed": false}},
	}
	raw, _ := json.Marshal(body)
	code, _, answers, _, err := f.br.HandleUsage(context.Background(), "prov-1", raw)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusOK {
		t.Fatalf("usage report: %d", code)
	}
	a, ok := answers[order.SandboxID]
	if !ok {
		t.Fatalf("the report was not answered for %s: %+v", order.SandboxID, answers)
	}
	return a.Verdict
}

func TestD1ARestoredKeyLiftsTheMarkOnAKeyEvent(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	order := d1SuspendThenMark(t, f)
	if err := f.br.applyFeedEvent(context.Background(), AccountEvent{Type: "key", KeyID: f.addr}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start after a key event: %d %s", code, body)
	}
	if v := d1UsageVerdict(t, f, order, f.br.Now()); v != "continue" {
		t.Fatalf("report after a key event: %s", v)
	}
}

func TestD1ARestoredKeyLiftsTheMarkOnASuspensionEvent(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	order := d1SuspendThenMark(t, f)
	if err := f.br.applyFeedEvent(context.Background(), AccountEvent{Type: "suspension", AccountID: "acc-1"}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start after a suspension event: %d %s", code, body)
	}
	if v := d1UsageVerdict(t, f, order, f.br.Now()); v != "continue" {
		t.Fatalf("report after a suspension event: %s", v)
	}
}

func TestD1ARestoredKeyLiftsTheMarkOnTheFiveMinuteRefresh(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	order := d1SuspendThenMark(t, f)
	cl := &clockBox{t: f.br.Now()}
	f.br.Now = cl.Now
	cl.advance(400 * time.Second)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("start after the refresh: %d %s", code, body)
	}
	if v := d1UsageVerdict(t, f, order, time.Unix(1800000000, 0)); v != "continue" {
		t.Fatalf("report after the refresh: %s", v)
	}
}

func TestD1AnOlderUsableReadFinishingLastCannotUnmarkTheKey(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	cl := &clockBox{t: f.br.Now()}
	f.br.Now = cl.Now
	oldKey := f.accounts.keys[f.addr]
	var reads atomic.Int64
	releaseOld := make(chan struct{})
	f.accounts.lookupHook = func(addr string) (Key, error) {
		if reads.Add(1) == 1 {
			<-releaseOld
			return oldKey, nil
		}
		k := oldKey
		k.Suspended = true
		return k, nil
	}
	oldDone := make(chan error, 1)
	go func() {
		oldDone <- f.br.applyFeedEvent(context.Background(), AccountEvent{Type: "key", KeyID: f.addr})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for reads.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if reads.Load() < 1 {
		t.Fatal("the older read never started")
	}
	cl.advance(time.Second)
	if err := f.br.applyFeedEvent(context.Background(), AccountEvent{Type: "key", KeyID: f.addr}); err != nil {
		t.Fatal(err)
	}
	close(releaseOld)
	if err := <-oldDone; err != nil {
		t.Fatal(err)
	}
	unusable, err := f.store.KeyUnusable(context.Background(), f.addr)
	if err != nil {
		t.Fatal(err)
	}
	if !unusable {
		t.Fatal("an older read that finished last must not lift the mark of a newer unusable read")
	}
}

func TestD1AnUnknownKeyEventCountsAsUnusable(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.accounts.lookupHook = func(addr string) (Key, error) {
		return Key{}, ErrKeyUnknown
	}
	if err := f.br.applyFeedEvent(context.Background(), AccountEvent{Type: "key", KeyID: f.addr}); err != nil {
		t.Fatal(err)
	}
	unusable, err := f.store.KeyUnusable(context.Background(), f.addr)
	if err != nil {
		t.Fatal(err)
	}
	if !unusable {
		t.Fatal("an unknown key must count as unusable")
	}
}

func TestD1ATransientReadErrorChangesNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.accounts.lookupHook = func(addr string) (Key, error) {
		return Key{}, context.DeadlineExceeded
	}
	if err := f.br.applyFeedEvent(context.Background(), AccountEvent{Type: "key", KeyID: f.addr}); err == nil {
		t.Fatal("a transient account error must be reported, not swallowed")
	}
	unusable, err := f.store.KeyUnusable(context.Background(), f.addr)
	if err != nil {
		t.Fatal(err)
	}
	if unusable {
		t.Fatal("a transient account error must not change the mark")
	}
}

func TestD1RequestsStoreNothingForAKeyThatIsUsableOrUnknown(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	if code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil); code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	f.accounts.lookupHook = func(string) (Key, error) { return Key{}, ErrKeyUnknown }
	for i := 0; i < 3; i++ {
		stranger, err := crypto.GenerateKey()
		if err != nil {
			t.Fatal(err)
		}
		hdr := f.signUserReq(t, http.MethodGet, "/api/sandbox", []byte{}, stranger)
		if code, _ := f.call(t, http.MethodGet, "/api/sandbox", []byte{}, hdr); code < 400 {
			t.Fatalf("a wallet the account service does not know must be refused, got %d", code)
		}
	}
	var rows int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM key_states`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("anyone can sign a request: it must not grow the database, got %d rows", rows)
	}
}
