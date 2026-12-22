package proxy

import (
	"context"
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestTheUserOfAnUnlabelledSandboxWithAnOpenRecordCanUseIt(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-rec", State: "started"}
	f := newAccountRouteFixture(t, []daytona.Sandbox{sb})
	if err := f.h.Account.Ledger.Create(context.Background(), acctusage.Record{
		SandboxID: "sb-rec", OrderID: "o-rec", AccountID: "acc-1",
		Rate: "1000:2000:3000", CPU: 1, MemGB: 1, DiskGB: 1,
	}); err != nil {
		t.Fatal(err)
	}

	startPayload := basePayload()
	startPayload["rate"] = accountTestRate
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/sandbox/sb-rec"},
		{http.MethodPost, "/api/sandbox/sb-rec/stop"},
		{http.MethodPost, "/api/sandbox/sb-rec/start"},
		{http.MethodDelete, "/api/sandbox/sb-rec"},
	} {
		p := basePayload()
		if tc.path == "/api/sandbox/sb-rec/start" {
			p = startPayload
		}
		if w := f.do(t, tc.method, tc.path, nil, p); w.Code < 200 || w.Code >= 300 {
			t.Errorf("%s %s: its own user must reach it, got %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	other := basePayload()
	other["account_id"] = "acc-2"
	if w := f.do(t, http.MethodGet, "/api/sandbox/sb-rec", nil, other); w.Code != http.StatusForbidden {
		t.Errorf("another account must get 403, got %d %s", w.Code, w.Body.String())
	}
	if w := f.do(t, http.MethodDelete, "/api/sandbox/sb-rec", nil, other); w.Code != http.StatusForbidden {
		t.Errorf("another account must not delete it, got %d %s", w.Code, w.Body.String())
	}
}
