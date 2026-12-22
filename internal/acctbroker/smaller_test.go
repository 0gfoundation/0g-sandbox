package acctbroker

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
)

type failingForwardStore struct {
	*SQLiteStore
	forwardErr error
}

func (s *failingForwardStore) SetOrderForward(ctx context.Context, id string, state OrderState, now int64) error {
	if s.forwardErr != nil {
		return s.forwardErr
	}
	return s.SQLiteStore.SetOrderForward(ctx, id, state, now)
}

func (s *failingForwardStore) AbandonPlacing(ctx context.Context, orderID string, now int64) error {
	if s.forwardErr != nil {
		return s.forwardErr
	}
	return s.SQLiteStore.AbandonPlacing(ctx, orderID, now)
}

func (s *failingForwardStore) AbandonPlacingWithDelete(ctx context.Context, orderID string, now int64, providerAppID, sandboxID string, payload []byte) error {
	if s.forwardErr != nil {
		return s.forwardErr
	}
	return s.SQLiteStore.AbandonPlacingWithDelete(ctx, orderID, now, providerAppID, sandboxID, payload)
}

func (s *failingForwardStore) CloseOrderWithDelete(ctx context.Context, orderID, providerAppID, sandboxID string, payload []byte, now int64) (int64, int64, error) {
	if s.forwardErr != nil {
		return 0, 0, s.forwardErr
	}
	rowID, attempts, err := s.SQLiteStore.CloseOrderWithDelete(ctx, orderID, providerAppID, sandboxID, payload, now)
	return rowID, attempts, err
}

func TestClosedItemClosesOrderInSameTransaction(t *testing.T) {
	f := newUsageFixture(t)
	inner := f.store
	failing := &failingForwardStore{SQLiteStore: inner, forwardErr: errors.New("forward failed")}
	f.br.Store = failing
	_, _, code, _ := f.report(t, nil)
	if code != http.StatusOK {
		t.Fatalf("code = %d", code)
	}
	ord, err := inner.GetOrder(context.Background(), "ord-2")
	if err != nil {
		t.Fatal(err)
	}
	if ord.State != OrderClosed {
		t.Fatalf("closed item left the order %s", ord.State)
	}
	f.br.Store = inner
	_, _, code2, answers2 := f.report(t, func(body map[string]any) {
		body["items"].([]map[string]any)[1]["run_secs"] = 30
	})
	if code2 != http.StatusOK || answers2["sbx-2"].Verdict != "continue" {
		t.Fatalf("repeat window answered from the stored one: %d %+v", code2, answers2["sbx-2"])
	}
}

func TestMixedHeaderSetsAnswer400OnBothRoutes(t *testing.T) {
	f := newUsageFixture(t)
	provKey, _ := crypto.GenerateKey()
	body := []byte(`{"window_start":1799999940,"window_end":1800000000,"items":[]}`)
	headers, err := appauth.SignWithNonce(provKey, "prov-1", "broker-1", http.MethodPost, "/v1/usage", body, nil, f.br.Now(), strings.Repeat("7", 32))
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, "/v1/usage", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("X-Wallet-Address", "0xabc")
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("usage route with both header sets: code %d", rec.Code)
	}

	uf := newUserFixture(t)
	uf.addListings()
	uf.br.ProviderGateway = NewGateway(uf.br.Key, uf.br.AppID, false)
	ub := createBody(uf, nil)
	uhdr := uf.signUserReq(t, http.MethodPost, "/api/sandbox", ub, uf.key)
	ureq, _ := http.NewRequest(http.MethodPost, "/api/sandbox", bytes.NewReader(ub))
	for k, v := range uhdr {
		ureq.Header.Set(k, v)
	}
	ureq.Header.Set("X-App-Id", "prov-1")
	urec := httptest.NewRecorder()
	uf.br.Handler().ServeHTTP(urec, ureq)
	if urec.Code != http.StatusBadRequest {
		t.Fatalf("user route with both header sets: code %d", urec.Code)
	}
}

func TestUserAndAppNoncesAreSeparateStores(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	appStore := NewAppNonceStore(store)
	userStore := NewUserNonceStore(store)
	until := time.Now().Add(5 * time.Minute)
	fresh, err := userStore.Use(context.Background(), "nonce-shared", until)
	if err != nil || !fresh {
		t.Fatalf("user nonce: %v %v", fresh, err)
	}
	fresh, err = appStore.Use(context.Background(), "nonce-shared", until)
	if err != nil {
		t.Fatal(err)
	}
	if !fresh {
		t.Fatal("a user nonce blocked the same app nonce: the stores are shared")
	}
	fresh, err = appStore.Use(context.Background(), "nonce-shared", until)
	if fresh || err != nil {
		t.Fatalf("app nonce replay accepted: %v %v", fresh, err)
	}
}

func TestUsageSnapshotLoadsOnlyNamedOrders(t *testing.T) {
	f := newUsageFixture(t)
	if err := f.store.CreateOrder(context.Background(), openOrder("ord-extra", "prov-1", "sbx-extra", "acc-9", "pr-9", "key-9")); err != nil {
		t.Fatal(err)
	}
	snap, err := f.store.UsageSnapshot(context.Background(), "prov-1", 1799999940, []string{"ord-1"}, []string{"sbx-1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range snap.orders {
		if o.ID != "ord-1" {
			t.Fatalf("snapshot loaded order %s outside the report", o.ID)
		}
	}
	if len(snap.orders) != 1 {
		t.Fatalf("snapshot orders = %d", len(snap.orders))
	}
}
