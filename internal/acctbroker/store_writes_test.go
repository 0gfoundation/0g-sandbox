package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"encoding/json"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"math/rand"
	"net/http"
)

func TestG5DesiredStateIsPassedOnEverywhere(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, _, payload []byte) (int, []byte, error) {
		if method == http.MethodGet && path == "/api/sandbox" {
			return http.StatusOK, []byte(`[{"id":"sbx-g5","state":"stopped","desiredState":"running","cpu":2,"memory":4,"disk":10}]`), nil
		}
		return http.StatusOK, []byte(`{"id":"sbx-g5","state":"stopped","desiredState":"running","cpu":2,"memory":4,"disk":10}`), nil
	})
	if err := f.store.CreateOrder(context.Background(), &Order{ID: "ord-g5", ProviderAppID: "prov-1", SandboxID: "sbx-g5", AccountID: "acc-1", PrincipalID: "pr-1", KeyID: f.addr, State: OrderOpen, CreatedAt: 1, UpdatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	code, body := f.call(t, http.MethodGet, "/api/sandbox/sbx-g5", nil, nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %s", code, body)
	}
	if !strings.Contains(string(body), `"desiredState":"running"`) {
		t.Fatalf("a get without desiredState hides a starting sandbox: %s", body)
	}
	code2, body2 := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if code2 != http.StatusOK {
		t.Fatalf("list: %d %s", code2, body2)
	}
	if !strings.Contains(string(body2), `"desiredState":"running"`) {
		t.Fatalf("a list without desiredState hides a starting sandbox: %s", body2)
	}
}

func TestTheCleanupPassKeepsWhatMustStayAndTotalsTheDays(t *testing.T) {
	_, s := k1OpenStore(t)
	old := k1Now - 40*86400
	old2 := k1Now - 39*86400
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `INSERT INTO orders
		(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at)
		VALUES ('ord-open','prov-1','sbx-open','acc-1','pr','key',1,1,1,1,1,1,'open',1,1,1)`); err != nil {
		t.Fatal(err)
	}
	k1InsertWindow(t, s, "prov-1", "sbx-open", "acc-1", old, k1Settled, [][2]int64{{500, 400}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-open", "acc-1", old2, k1Settled, [][2]int64{{700, 600}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-pend", "acc-1", old, k1Pending, [][2]int64{{100, 90}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-ref", "acc-1", old, k1Refused, [][2]int64{{200, 180}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-closed", "acc-1", old, k1Settled, [][2]int64{{300, 250}}, true)
	k1InsertWindow(t, s, "prov-1", "sbx-gone", "acc-2", old, k1Settled, [][2]int64{{900, 800}}, false)
	k1InsertWindow(t, s, "prov-1", "sbx-new", "acc-2", k1Now-86400, k1Settled, [][2]int64{{60, 50}}, false)

	if _, err := s.CleanOldRows(ctx, 30, k1Now); err != nil {
		t.Fatal(err)
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE sandbox_id='sbx-gone'`); got != 0 {
		t.Fatalf("settled old window not deleted: %d", got)
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE sandbox_id='sbx-open' AND window_start=?`, old); got != 0 {
		t.Fatal("a minute that is not the newest of an open order was kept")
	}
	for _, sbx := range []string{"sbx-open", "sbx-pend", "sbx-closed", "sbx-new"} {
		if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE sandbox_id=?`, sbx); got != 1 {
			t.Fatalf("%s: %d windows left, want 1", sbx, got)
		}
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM account_outbox WHERE sandbox_id='sbx-pend'`); got != 1 {
		t.Fatal("the outbox row of a pending window was deleted")
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM account_outbox WHERE sandbox_id='sbx-ref'`); got != 0 {
		t.Fatal("a refused outbox row older than the keep window was kept")
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM account_outbox WHERE sandbox_id='sbx-closed'`); got != 0 {
		t.Fatal("a sent outbox row older than three days was kept")
	}
	if got := k1Count(t, s, `SELECT COUNT(*) FROM account_outbox WHERE sandbox_id='sbx-new'`); got != 1 {
		t.Fatal("a recently sent outbox row was deleted")
	}
	var rows int64
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM usage_days`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("usage_days rows = %d, want one per account", rows)
	}
	var minutes, amt, prov int64
	if err := s.db.QueryRow(`SELECT minutes, account_micros, provider_micros FROM usage_days WHERE account_id='acc-2'`).Scan(&minutes, &amt, &prov); err != nil {
		t.Fatal(err)
	}
	if minutes != 1 || amt != 900 || prov != 800 {
		t.Fatalf("acc-2 day row = %d/%d/%d, want 1/900/800", minutes, amt, prov)
	}
	if err := s.db.QueryRow(`SELECT minutes, account_micros, provider_micros FROM usage_days WHERE account_id='acc-1'`).Scan(&minutes, &amt, &prov); err != nil {
		t.Fatal(err)
	}
	if minutes != 2 || amt != 800 || prov != 650 {
		t.Fatalf("acc-1 day row = %d/%d/%d, want the deleted older minute and the closing one 2/800/650", minutes, amt, prov)
	}
}

func TestTotalsSurviveAKillBetweenEveryStatement(t *testing.T) {
	const keepDays = 30
	oldBatch := cleanBatchRows
	cleanBatchRows = 5
	t.Cleanup(func() { cleanBatchRows = oldBatch })
	fill := func(t *testing.T) (*SQLiteStore, map[string]k1Totals) {
		_, s := k1OpenStore(t)
		rng := rand.New(rand.NewSource(31))
		charged := map[string]k1Totals{}
		for i := 0; i < 40; i++ {
			acc := fmt.Sprintf("acc-%d", i%3)
			ws := k1Now - int64(rng.Intn(60*24*60))*60
			amt := [][2]int64{{int64(rng.Intn(5000)) + 1, int64(rng.Intn(4000))}}
			status := []k1Status{k1Pending, k1Settled, k1Settled, k1Refused}[rng.Intn(4)]
			k1InsertWindow(t, s, "prov-1", fmt.Sprintf("sbx-r-%02d", i), acc, ws, status, amt, rng.Intn(10) == 0)
			if status == k1Settled {
				tt := charged[acc]
				charged[acc] = k1Totals{tt.minutes + 1, tt.accountMicros + amt[0][0], tt.providerMicros + amt[0][1]}
			}
		}
		return s, charged
	}
	steps, deletedBefore := 0, map[int64]bool{}
	for k := 1; ; k++ {
		s, charged := fill(t)
		at := 0
		s.cleanHook = func() error {
			if at++; at == k {
				return errK1Killed
			}
			return nil
		}
		_, err := s.CleanOldRows(context.Background(), keepDays, k1Now)
		k1AssertCharged(t, s, charged)
		deletedBefore[k1Count(t, s, `SELECT COUNT(*) FROM usage_windows`)] = true
		if err == nil {
			steps = k - 1
			break
		}
		if !errors.Is(err, errK1Killed) {
			t.Fatalf("killed at step %d: %v", k, err)
		}
		s.cleanHook = nil
		if _, err := s.CleanOldRows(context.Background(), keepDays, k1Now); err != nil {
			t.Fatal(err)
		}
		k1AssertCharged(t, s, charged)
		if got := k1Count(t, s, `SELECT COUNT(*) FROM usage_windows WHERE window_start < ? AND item_closed=0
			AND NOT EXISTS (SELECT 1 FROM account_outbox o WHERE o.provider_app_id=usage_windows.provider_app_id
				AND o.sandbox_id=usage_windows.sandbox_id AND o.window_start=usage_windows.window_start AND o.sent_at=0 AND o.never_resend=0)`,
			k1Now-keepDays*86400); got != 0 {
			t.Fatalf("killed at step %d: %d old minutes are left after the next pass", k, got)
		}
	}
	if steps < 30 || len(deletedBefore) < 3 {
		t.Fatalf("the pass was killed at %d steps with %d different numbers of minutes left: the kill does not reach its later steps", steps, len(deletedBefore))
	}
}

func TestQ1ThirdInsertFailureLeavesNothing(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		t.Errorf("the provider was asked anyway: %v", c)
		return 0, nil, nil
	}
	f.br.ProviderGateway = gw
	if _, err := f.store.db.Exec(`CREATE TRIGGER q1_no_forward BEFORE INSERT ON placing_forwards
		BEGIN SELECT RAISE(ABORT, 'q1 refuses forwards'); END;`); err != nil {
		t.Fatal(err)
	}
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusInternalServerError {
		t.Fatalf("code = %d body %s", code, body)
	}
	q1WantNothingStored(t, f.store, gw)
}

func TestQ2StuckOrderPassIsCapped(t *testing.T) {
	store, br, cl, _ := q2Fixture(t)
	now := cl.Now()
	for i := 0; i < 102; i++ {
		q2Order(t, store, now, fmt.Sprintf("ord-cap-%03d", i), OrderPlacing, 33*time.Minute)
	}
	if err := br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	var abandoned int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM orders WHERE state=?`, string(OrderAbandoned)).Scan(&abandoned); err != nil {
		t.Fatal(err)
	}
	if abandoned != 100 {
		t.Fatalf("%d stuck orders abandoned in one pass, want 100", abandoned)
	}
	if err := br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	var after int64
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM orders WHERE state=?`, string(OrderAbandoned)).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != 102 {
		t.Fatalf("%d abandoned after the second pass, want 102", after)
	}
}

func TestR5AttemptIsSavedWithAContextThatOutlivesThePass(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.PassDeadline = 50 * time.Millisecond
	gate := &r5HangingGateway{release: make(chan struct{})}
	f.br.ProviderGateway = gate
	defer gate.shutdown()
	r5DueDeletes(t, f, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := f.br.ProcessProviderDeletes(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	gate.shutdown()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var attempts int64
		if err := f.store.db.QueryRow(`SELECT attempts FROM provider_deletes WHERE done=0`).Scan(&attempts); err == nil && attempts == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the straggler's attempt was not saved after its pass context expired")
}

func TestB3NoLookupInsideARequestAfterTheFirst(t *testing.T) {
	f := newHTTPUsageFixture(t)
	provSigner := crypto.PubkeyToAddress(f.provKey.PublicKey)
	res := &b3Resolver{delay: 2 * time.Second, signers: map[string]common.Address{"prov-1": provSigner}, lifetime: 300 * time.Second}
	f.br.Resolver = res

	window := alignedNow() - 60
	first := b3Raw(f, map[string]any{
		"window_start": window, "window_end": window + 60,
		"items": []map[string]any{
			{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-sbx-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
				"run_secs": 45, "present": true, "closed": false},
		},
	})
	if code := b3Serve(f, f.provKey, "prov-1", 1, first); code != http.StatusOK {
		t.Fatalf("first report: %d", code)
	}
	for i := 0; i < 15; i++ {
		raw := b3Raw(f, map[string]any{
			"window_start": window - int64(60*(i+1)), "window_end": window - int64(60*i),
			"items": []map[string]any{
				{"sandbox_id": "sbx-1", "order_id": "ord-1", "account_id": "acc-sbx-1", "cpu": 2, "mem_gb": 4, "disk_gb": 10,
					"run_secs": 45, "present": true, "closed": false},
			},
		})
		start := time.Now()
		code := b3Serve(f, f.provKey, "prov-1", int64(i+2), raw)
		elapsed := time.Since(start)
		if code != http.StatusOK {
			t.Fatalf("report %d: %d", i, code)
		}
		if elapsed >= res.delay {
			t.Fatalf("report %d waited in the request for a lookup: %s", i, elapsed)
		}
	}
}

func TestD5ALimitThatIsPresentIsRefusedWithTheFieldNamed(t *testing.T) {
	cases := []struct {
		name  string
		body  map[string]any
		field string
	}{
		{"empty providers", map[string]any{"providers": []string{}}, "providers"},
		{"providers not a list", map[string]any{"providers": "prov-1"}, "providers"},
		{"max hourly zero", map[string]any{"max_hourly_micros": 0}, "max_hourly_micros"},
		{"max hourly negative", map[string]any{"max_hourly_micros": -5}, "max_hourly_micros"},
		{"max hourly not a number", map[string]any{"max_hourly_micros": "1000"}, "max_hourly_micros"},
		{"max rate empty", map[string]any{"max_rate": map[string]any{}}, "max_rate"},
		{"max rate negative", map[string]any{"max_rate": map[string]any{"cpu_ksec_micros": -1}}, "cpu_ksec_micros"},
		{"an empty provider", map[string]any{"provider_app_id": ""}, "provider_app_id"},
		{"no provider", map[string]any{"provider_app_id": nil}, "provider_app_id"},
		{"an empty size", map[string]any{"size": map[string]any{}}, "size"},
		{"no size", map[string]any{"size": nil}, "size"},
		{"max rate unknown field", map[string]any{"max_rate": map[string]any{"surprise": 1}}, "surprise"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
			body := map[string]any{"snapshot": "agentdna-base"}
			for k, v := range tc.body {
				body[k] = v
			}
			raw, _ := json.Marshal(body)
			createsBefore := f.prov1.creates.Load() + f.prov2.creates.Load()
			code, resp := f.call(t, http.MethodPost, "/api/sandbox", raw, nil)
			if code != http.StatusBadRequest {
				t.Fatalf("code = %d body %s, want 400", code, resp)
			}
			var parsed map[string]any
			json.Unmarshal(resp, &parsed)
			if parsed["field"] != tc.field {
				t.Fatalf("body = %s, want field %s", resp, tc.field)
			}
			if f.prov1.creates.Load()+f.prov2.creates.Load() != createsBefore {
				t.Fatal("a refused create reached a provider")
			}
			orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
			if len(orders) != 0 {
				t.Fatalf("a refused create left orders behind: %+v", orders)
			}
		})
	}
}
