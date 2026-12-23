package acctbroker

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestExpiredKeyRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	k := f.accounts.keys[f.addr]
	k.ExpiresAt = f.br.Now().Add(-time.Hour).Unix()
	f.accounts.keys[f.addr] = k
	code, _ := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if code != http.StatusForbidden {
		t.Fatalf("expired key: code %d", code)
	}
}

func TestSuspendedKeyRefused(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	k := f.accounts.keys[f.addr]
	k.Suspended = true
	f.accounts.keys[f.addr] = k
	code, _ := f.call(t, http.MethodGet, "/api/sandbox", nil, nil)
	if code != http.StatusForbidden {
		t.Fatalf("suspended key: code %d", code)
	}
}

func TestStartRequiresServeVerdict(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	sbx := orders[0].SandboxID
	f.accounts.verdictCalls.Store(0)
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: false, Reason: "over_budget"}
	code2, _ := f.call(t, http.MethodPost, "/api/sandbox/"+sbx+"/start", nil, nil)
	if code2 != http.StatusForbidden {
		t.Fatalf("start without serve verdict: code %d", code2)
	}
	if f.accounts.verdictCalls.Load() == 0 {
		t.Fatal("start did not ask for a verdict")
	}
}

func TestCreateTreatsScopeWithoutBudgetAsUnlimited(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.accounts.verdicts["acc-1/pr-1/"+f.addr] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}}
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create with a scope that has no budget: code %d %s", code, body)
	}
}
