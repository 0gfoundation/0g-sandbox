package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestDaytonaBillable_SkipsAccountSandboxes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[{"id":"sb-chain","state":"started","labels":{"daytona-owner":"0xU"}},
			{"id":"sb-acct","state":"started","labels":{"daytona-owner":"acct:a","0g-billing":"account"}}]`))
	}))
	t.Cleanup(srv.Close)

	b := daytonaBillable{c: daytona.NewClient(srv.URL, "key")}
	ids, err := b.BillableSandboxIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ids["sb-acct"] {
		t.Error("account sandbox must never be billable for the chain generator")
	}
	if !ids["sb-chain"] {
		t.Error("chain sandbox must stay billable")
	}
}
