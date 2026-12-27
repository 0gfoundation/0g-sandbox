package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

type stepClock struct{ now int64 }

func (f *userFixture) stepClock(at int64) *stepClock {
	c := &stepClock{at}
	f.br.Now = func() time.Time { return time.Unix(c.now, 0) }
	return c
}

func (f *userFixture) reportMinute(t *testing.T, provider string, start int64, runSecs map[string]int64) {
	t.Helper()
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1", OrderOpen)
	if err != nil {
		t.Fatal(err)
	}
	items := []map[string]any{}
	for _, o := range orders {
		if run, named := runSecs[o.SandboxID]; named && o.ProviderAppID == provider {
			items = append(items, map[string]any{"sandbox_id": o.SandboxID, "order_id": o.ID, "account_id": o.AccountID,
				"cpu": o.CPU, "mem_gb": o.MemGB, "disk_gb": o.DiskGB, "run_secs": run, "present": true, "closed": false})
		}
	}
	raw, _ := json.Marshal(map[string]any{"window_start": start, "window_end": start + 60, "items": items})
	if code, body, _, _, err := f.br.HandleUsage(context.Background(), provider, raw); err != nil || code != http.StatusOK {
		t.Fatalf("report of minute %d: %d %s %v", start, code, body, err)
	}
}

func (f *userFixture) drainTaken(t *testing.T) {
	t.Helper()
	if err := f.br.DrainOutbox(context.Background(), 10000); err != nil {
		t.Fatal(err)
	}
}

func (f *userFixture) createOne(t *testing.T) (int, string) {
	t.Helper()
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	var parsed struct {
		ID string `json:"id"`
	}
	json.Unmarshal(body, &parsed)
	return code, parsed.ID
}

func moneyForOne(t *testing.T) (*userFixture, *stepClock) {
	f := n1Fixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.n1SetServeLeft(n1Cost10(t, f.prov1.rate))
	return f, f.stepClock(1_800_000_000)
}

func TestASandboxBeingCreatedCountsUntilItRan(t *testing.T) {
	f, clock := moneyForOne(t)
	clock.now += 20
	code, first := f.createOne(t)
	if code != http.StatusOK {
		t.Fatalf("the create the money covers: %d", code)
	}
	minute := int64(1_800_000_000)
	for ; minute < 1_800_000_000+5*60; minute += 60 {
		clock.now = minute + 65
		f.reportMinute(t, "prov-1", minute, map[string]int64{first: 0})
		f.drainTaken(t)
		if code, _ := f.createOne(t); code != http.StatusForbidden {
			t.Fatalf("minute %d of a slow create: a second create answered %d", (minute-1_800_000_000)/60, code)
		}
	}
	clock.now = minute + 65
	f.reportMinute(t, "prov-1", minute, map[string]int64{first: 30})
	f.drainTaken(t)
	clock.now = minute + 125
	f.reportMinute(t, "prov-1", minute+60, map[string]int64{first: 0})
	f.drainTaken(t)
	if code, _ := f.createOne(t); code != http.StatusOK {
		t.Fatalf("the first sandbox ran and stopped: a second create answered %d", code)
	}
}

func TestASandboxThatNeverCameUpStopsCountingAfterHalfAnHour(t *testing.T) {
	f, clock := moneyForOne(t)
	clock.now += 20
	_, first := f.createOne(t)
	created := clock.now
	for minute := int64(1_800_000_000); minute < 1_800_000_000+32*60; minute += 60 {
		clock.now = minute + 65
		f.reportMinute(t, "prov-1", minute, map[string]int64{first: 0})
		f.drainTaken(t)
	}
	clock.now = created + comingUpSecs
	if code, _ := f.createOne(t); code != http.StatusForbidden {
		t.Fatalf("at half an hour: %d", code)
	}
	clock.now++
	if code, _ := f.createOne(t); code != http.StatusOK {
		t.Fatalf("a second later: %d", code)
	}
}

func TestASandboxBeingRestoredCountsUntilItRan(t *testing.T) {
	f, clock := moneyForOne(t)
	runs := map[string]int64{}
	for _, n := range []string{"a", "b", "c"} {
		n1OpenOrder(t, f, "order-"+n, "sbx-"+n, "pr-1", f.addr)
		runs["sbx-"+n] = 0
	}
	clock.now += 65
	f.reportMinute(t, "prov-1", 1_800_000_000, runs)
	f.drainTaken(t)
	answers := []int{}
	for i, n := range []string{"a", "b", "c"} {
		began := int64(1_800_000_000 + 120*(i+1))
		clock.now = began + 10
		code, _ := f.call(t, http.MethodPost, "/api/sandbox/sbx-"+n+"/start", nil, nil)
		answers = append(answers, code)
		for k := int64(0); k < 2; k++ {
			clock.now = began + 65 + k*60
			f.reportMinute(t, "prov-1", began+k*60, runs)
			f.drainTaken(t)
		}
	}
	if !slices.Equal(answers, []int{200, 403, 403}) {
		t.Fatalf("three restores with money for one answered %v", answers)
	}
}

func TestARefusedStartFreesTheMoneyAndGivesTheOrderBack(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		err    error
		undone bool
	}{
		{"never sent", 0, ErrRequestUnsent, true},
		{"refused", http.StatusConflict, nil, true},
		{"not ready", http.StatusServiceUnavailable, nil, true},
		{"no answer", 0, context.DeadlineExceeded, false},
		{"lost behind the provider", http.StatusBadGateway, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, clock := moneyForOne(t)
			real := f.br.ProviderGateway
			starter := n1AddSecondKey(t, f)
			starterID := strings.ToLower(crypto.PubkeyToAddress(starter.PublicKey).Hex())
			n1OpenOrder(t, f, "order-1", "sbx-1", "pr-1", f.addr)
			clock.now += 65
			f.reportMinute(t, "prov-1", 1_800_000_000, map[string]int64{"sbx-1": 0})
			f.drainTaken(t)
			f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, body, payload []byte) (int, []byte, error) {
				if strings.HasSuffix(path, "/start") {
					return tc.status, []byte(`{"error":"no"}`), tc.err
				}
				return real.Forward(ctx, l, method, path, body, payload)
			})
			if code, body := n1Call(t, f, starter, http.MethodPost, "/api/sandbox/sbx-1/start", nil); code < 400 {
				t.Fatalf("the start answered %d %s", code, body)
			}
			order, err := f.store.GetOrder(context.Background(), "order-1")
			if err != nil {
				t.Fatal(err)
			}
			wantKey, wantCreate := f.addr, http.StatusOK
			if !tc.undone {
				wantKey, wantCreate = starterID, http.StatusForbidden
			}
			if order.KeyID != wantKey {
				t.Errorf("the order is charged to %s, want %s", order.KeyID, wantKey)
			}
			if code, _ := f.createOne(t); code != wantCreate {
				t.Errorf("a create right after it answered %d, want %d", code, wantCreate)
			}
		})
	}
}

func TestOfTwoStartsAtOnceTheAcceptedOnePays(t *testing.T) {
	f, _ := moneyForOne(t)
	n1OpenOrder(t, f, "order-1", "sbx-1", "pr-1", f.addr)
	first, second := n1AddSecondKey(t, f), n1AddSecondKey(t, f)
	firstID := strings.ToLower(crypto.PubkeyToAddress(first.PublicKey).Hex())
	secondID := strings.ToLower(crypto.PubkeyToAddress(second.PublicKey).Hex())
	var starts atomic.Int64
	underWay, letGo := make(chan struct{}), make(chan struct{})
	f.br.ProviderGateway = forwardFunc(func(context.Context, *Listing, string, string, []byte, []byte) (int, []byte, error) {
		if starts.Add(1) == 1 {
			close(underWay)
			<-letGo
			return http.StatusOK, []byte(`{"id":"sbx-1","state":"starting"}`), nil
		}
		return http.StatusBadRequest, []byte(`{"message":"State change in progress"}`), nil
	})
	start := func(key *ecdsa.PrivateKey) chan int {
		answered := make(chan int, 1)
		go func() {
			code, _ := n1Call(t, f, key, http.MethodPost, "/api/sandbox/sbx-1/start", nil)
			answered <- code
		}()
		return answered
	}
	accepted := start(first)
	<-underWay
	refused := start(second)
	time.Sleep(100 * time.Millisecond)
	if n := starts.Load(); n != 1 {
		t.Errorf("%d starts of one sandbox were under way at once", n)
	}
	close(letGo)
	if a, r := <-accepted, <-refused; a != http.StatusOK || r != http.StatusBadRequest {
		t.Fatalf("the two starts were answered %d and %d", a, r)
	}
	order, err := f.store.GetOrder(context.Background(), "order-1")
	if err != nil {
		t.Fatal(err)
	}
	if order.KeyID != firstID {
		t.Fatalf("the running sandbox is charged to %s, want the accepted start's %s (refused: %s, before: %s)", order.KeyID, firstID, secondID, f.addr)
	}
}

func TestTheStoreTellsHowOldAnAccountsChargesAre(t *testing.T) {
	store := openTestStore(t)
	for i, w := range []struct {
		account string
		start   int64
	}{{"acc-both", 600}, {"acc-both", 60}, {"acc-both", 660}, {"acc-new", 720}, {"acc-old", 540}, {"acc-old", 120}} {
		if err := store.InsertUsageWindow(context.Background(), "prov-1", fmt.Sprintf("sbx-%d", i), w.start, []byte(`{}`), []byte(`{}`), []byte(`{}`),
			[]AccountItem{{EventID: fmt.Sprintf("event-%d", i), AccountID: w.account}}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.PendingOutboxAccounts(context.Background(), 600, 1<<62)
	if err != nil {
		t.Fatal(err)
	}
	want := []AccountBacklog{{"acc-both", 600, true}, {"acc-new", 720, false}, {"acc-old", 0, true}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
