package acctbroker

import (
	"context"
	"net/http"
	"testing"
)

func TestAReportDuringAStartIsAnsweredForTheStarter(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	order := d11Create(t, f)
	stopped := TripleVerdict{AccountID: "acc-1", PrincipalID: order.PrincipalID, KeyID: order.KeyID, Serve: false, Reason: "over_budget", RefreshedAt: f.br.Now().Unix()}
	if err := f.store.SetTripleVerdict(context.Background(), stopped); err != nil {
		t.Fatal(err)
	}
	caller, _ := d11SecondKey(t, f, true)
	var during ItemAnswer
	f.br.ProviderGateway = forwardFunc(func(_ context.Context, _ *Listing, _, _ string, _, _ []byte) (int, []byte, error) {
		_, answers := d11Report(t, f, order, f.br.Now().Unix()-60)
		during = answers[order.SandboxID]
		return http.StatusOK, []byte(`{"id":"` + order.SandboxID + `","state":"started"}`), nil
	})
	if code, body := caller.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil); code != http.StatusOK {
		t.Fatalf("start = %d %s", code, body)
	}
	if during.Verdict != "continue" {
		t.Errorf("a report during the start was answered %+v: it stops the sandbox that is starting", during)
	}
}

func TestAStartThatWasRefusedLeavesTheBillWhereItWas(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answer  func() (int, []byte, error)
		starter bool
	}{
		{"refused", func() (int, []byte, error) { return http.StatusConflict, []byte(`{"error":"busy"}`), nil }, false},
		{"failed at the provider", func() (int, []byte, error) { return http.StatusInternalServerError, []byte(`{}`), nil }, true},
		{"not ready", func() (int, []byte, error) { return http.StatusServiceUnavailable, []byte(`{}`), nil }, false},
		{"never sent", func() (int, []byte, error) { return 0, nil, ErrRequestUnsent }, false},
		{"not answered", func() (int, []byte, error) { return 0, nil, ErrRequestUnanswered }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			order := d11Create(t, f)
			caller, addr := d11SecondKey(t, f, true)
			f.br.ProviderGateway = forwardFunc(func(context.Context, *Listing, string, string, []byte, []byte) (int, []byte, error) {
				return tc.answer()
			})
			if code, _ := caller.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil); code < 400 {
				t.Fatalf("start = %d", code)
			}
			fresh, err := f.store.GetOrder(context.Background(), order.ID)
			if err != nil {
				t.Fatal(err)
			}
			if (fresh.KeyID == addr) != tc.starter {
				t.Errorf("the order charges %s/%s; want the starter's: %v", fresh.PrincipalID, fresh.KeyID, tc.starter)
			}
		})
	}
}
