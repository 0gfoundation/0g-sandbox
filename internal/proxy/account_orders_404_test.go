package proxy

import (
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestOrdersListAnswers404WithoutASampler(t *testing.T) {
	f := newAdminFixture(t, [][]daytona.Sandbox{{}})
	f.h.Account.Orders = nil
	w := f.walletDo(t, f.adminKey, http.MethodGet, "/api/account/orders", nil, false, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("the order list without a sampler must answer 404 as retire does, got %d: %s", w.Code, w.Body.String())
	}
}
