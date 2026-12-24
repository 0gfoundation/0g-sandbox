package acctbroker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

type moveOnCase struct {
	name          string
	oneShotStatus int
	oneShotBody   string

	wantStatus    int
	wantInBody    string
	wantProvider  string
	wantOpen      int
	wantAbandoned int
	wantFirstNext string
}

func moveOnTable() []moveOnCase {
	return []moveOnCase{
		{name: "400", oneShotStatus: http.StatusBadRequest, oneShotBody: `{"error":"no room"}`,
			wantStatus: http.StatusOK, wantProvider: "prov-2", wantOpen: 1, wantAbandoned: 1},
		{name: "403", oneShotStatus: http.StatusForbidden, oneShotBody: `{"error":"forbidden"}`,
			wantStatus: http.StatusOK, wantProvider: "prov-2", wantOpen: 1, wantAbandoned: 1},
		{name: "404", oneShotStatus: http.StatusNotFound, oneShotBody: `{"error":"no such snapshot"}`,
			wantStatus: http.StatusOK, wantProvider: "prov-2", wantOpen: 1, wantAbandoned: 1},
		{name: "409 rate mismatch", oneShotStatus: http.StatusConflict,
			oneShotBody: `{"error":"rate_mismatch","rate":{"cpu_ksec_micros":1,"mem_gb_ksec_micros":2,"disk_gb_kmin_micros":3}}`,
			wantStatus:  http.StatusOK, wantProvider: "prov-2", wantOpen: 1, wantAbandoned: 1},
		{name: "409 name exists", oneShotStatus: http.StatusConflict,
			oneShotBody: `{"error":"Sandbox with name x already exists","message":"Sandbox with name x already exists"}`,
			wantStatus:  http.StatusConflict, wantInBody: "already exists", wantAbandoned: 1},
		{name: "409 order_in_progress", oneShotStatus: http.StatusConflict, oneShotBody: `{"error":"order_in_progress"}`,
			wantStatus: http.StatusConflict, wantInBody: "order_in_progress", wantAbandoned: 1},
		{name: "422", oneShotStatus: http.StatusUnprocessableEntity, oneShotBody: `{"error":"no seal"}`,
			wantStatus: http.StatusOK, wantProvider: "prov-2", wantOpen: 1, wantAbandoned: 1},
		{name: "429", oneShotStatus: http.StatusTooManyRequests, oneShotBody: `{"error":"busy"}`,
			wantStatus: http.StatusOK, wantProvider: "prov-2", wantOpen: 1, wantAbandoned: 1},
		{name: "500", oneShotStatus: http.StatusInternalServerError, oneShotBody: `{"error":"boom"}`,
			wantStatus: http.StatusInternalServerError, wantInBody: "boom", wantAbandoned: 1,
			wantFirstNext: "prov-2"},
		{name: "502", oneShotStatus: http.StatusBadGateway, oneShotBody: `{"error":"upstream"}`,
			wantStatus: http.StatusBadGateway, wantInBody: "upstream", wantAbandoned: 1,
			wantFirstNext: "prov-2"},
	}
}

func countOrderStates(t *testing.T, f *userFixture) (open, abandoned int) {
	t.Helper()
	orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range orders {
		switch o.State {
		case OrderOpen:
			open++
		case OrderAbandoned:
			abandoned++
		}
	}
	return open, abandoned
}

func TestCreateMovesOnWhenTheFirstProviderSaysNotHere(t *testing.T) {
	for _, c := range moveOnTable() {
		t.Run(c.name, func(t *testing.T) {
			f := stopTestFixture(t)
			f.prov1.oneShotStatus = c.oneShotStatus
			f.prov1.oneShotAnswer.Store(c.oneShotBody)
			code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
			if code != c.wantStatus {
				t.Fatalf("create = %d %s", code, body)
			}
			if c.wantInBody != "" && !strings.Contains(string(body), c.wantInBody) {
				t.Fatalf("create body = %s", body)
			}
			var resp map[string]any
			json.Unmarshal(body, &resp)
			provider, _ := resp["provider_app_id"].(string)
			if provider != c.wantProvider {
				t.Fatalf("provider = %q, want %q", provider, c.wantProvider)
			}
			if f.prov2.creates.Load() != 0 && c.wantProvider != "prov-2" {
				t.Fatalf("the second provider was asked %d times", f.prov2.creates.Load())
			}
			open, abandoned := countOrderStates(t, f)
			if open != c.wantOpen || abandoned != c.wantAbandoned {
				t.Fatalf("orders: open %d, abandoned %d, want %d and %d", open, abandoned, c.wantOpen, c.wantAbandoned)
			}
			if c.wantFirstNext != "" {
				code2, body2 := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
				if code2 != http.StatusOK {
					t.Fatalf("the next create = %d %s", code2, body2)
				}
				var resp2 map[string]any
				json.Unmarshal(body2, &resp2)
				if got, _ := resp2["provider_app_id"].(string); got != c.wantFirstNext {
					t.Fatalf("the next create went to %q first, want %q", got, c.wantFirstNext)
				}
			}
		})
	}
}

func TestCreateNamedProviderRefusalIsPassedOn(t *testing.T) {
	f := stopTestFixture(t)
	f.prov1.oneShotStatus = http.StatusBadRequest
	f.prov1.oneShotAnswer.Store(`{"error":"no room here either"}`)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
		b["provider_app_id"] = "prov-1"
	}), nil)
	if code != http.StatusBadRequest || !strings.Contains(string(body), "no room here either") {
		t.Fatalf("create = %d %s", code, body)
	}
	if f.prov2.creates.Load() != 0 {
		t.Fatal("a create that names its provider tried another one")
	}
}

func addUnsentThirdProvider(t *testing.T, f *userFixture) {
	t.Helper()
	now := f.br.Now()
	l := &Listing{AppID: "prov-3", URL: "http://127.0.0.1:1", Registry: f.br.Registry, ChainID: f.br.ChainID,
		Owner: strings.ToLower(f.ownerAddr.Hex()), Nonce: "prov-3", ExpiresAt: now.Add(time.Hour).Unix(),
		State: ListingListed, Rate: f.prov2.rate, BrokerAppID: "broker-1", FirstListedAt: now.Unix() - 3600,
		CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	letIn(t, f.store, "prov-3", strings.ToLower(f.ownerAddr.Hex()), now.Unix()-1)
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "prov-3",
		[]SnapshotSize{{Name: "agentdna-base", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
}

func TestCreateFirstRefusalIsTheAnswerWhenNobodyTakesIt(t *testing.T) {
	f := stopTestFixture(t)
	f.prov1.oneShotStatus = http.StatusBadRequest
	f.prov1.oneShotAnswer.Store(`{"error":"the first did not want it"}`)
	f.prov2.oneShotStatus = http.StatusForbidden
	f.prov2.oneShotAnswer.Store(`{"error":"the second did not want it either"}`)
	addUnsentThirdProvider(t, f)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("create = %d %s", code, body)
	}
	if !strings.Contains(string(body), "the first did not want it") {
		t.Fatalf("the customer should hear the first refusal, got %s", body)
	}
	if strings.Contains(string(body), "the second") {
		t.Fatalf("the second refusal replaced the first: %s", body)
	}
	open, abandoned := countOrderStates(t, f)
	if open != 0 || abandoned != 3 {
		t.Fatalf("orders: open %d, abandoned %d", open, abandoned)
	}
}

func TestCreateAsksNobodyFurtherAfterSixtySeconds(t *testing.T) {
	f := stopTestFixture(t)
	clock := setStopClock(f, stopTestT0)
	f.prov1.oneShotStatus = http.StatusBadRequest
	f.prov1.oneShotAnswer.Store(`{"error":"the first needs a minute"}`)
	gate := make(chan struct{})
	f.prov1.createGate.Store(gate)
	answered := make(chan int, 1)
	go func() {
		code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
		answered <- code
	}()
	for end := time.Now().Add(2 * time.Second); f.prov1.creates.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the create never reached the first provider")
		}
	}
	clock.Store(stopTestT0 + 61)
	close(gate)
	select {
	case code := <-answered:
		if code != http.StatusBadRequest {
			t.Fatalf("create = %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the create never came back")
	}
	if f.prov2.creates.Load() != 0 {
		t.Fatalf("another provider was asked after sixty seconds")
	}
}
