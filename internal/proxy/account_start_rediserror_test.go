package proxy

import (
	"net/http"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestAccountRouteStartAnswersUnavailableWhenTheOrderKeyIsUnreadable(t *testing.T) {
	sb := daytona.Sandbox{ID: "sb-a", State: "stopped", CPU: 2, Memory: 4, Disk: 10, Labels: map[string]string{
		ownerLabel: "acct:acc-1", billingLabel: "account", orderLabel: "o-err", rateLabel: "1000:2000:3000"}}
	f := newAccountRouteFixture(t, []daytona.Sandbox{sb})
	f.mr.HSet("acctorder:o-err", "state", "junk")

	p := basePayload()
	p["rate"] = accountTestRate
	w := f.do(t, http.MethodPost, "/api/sandbox/sb-a/start", nil, p)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a start whose closed-order check cannot read Redis must answer 503, got %d %s", w.Code, w.Body.String())
	}
}
