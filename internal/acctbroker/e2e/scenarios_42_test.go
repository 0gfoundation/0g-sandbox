package e2e_test

import (
	"net/http"
	"testing"
	"time"
)

func TestS42StockDaytonaIgnoresThePorts(t *testing.T) {
	for name, failedDeletes := range map[string]int{"the delete works": 0, "the first delete fails": 1} {
		t.Run(name, func(t *testing.T) {
			e := readyEnv(t)
			e.daytonaF.setStock(true)
			e.daytonaF.fail(http.MethodDelete, "/api/sandbox/sbx-1", failedDeletes)
			code, out := e.user(t, http.MethodPost, "/api/sandbox", `{"snapshot":"snap-1","publicPorts":[8080]}`)
			t.Logf("create with ports at a stock Daytona: %d %v", code, out)
			if code < 500 {
				t.Fatalf("create = %d %v, want an error: every port of that sandbox is public", code, out)
			}
			e.runFor(time.Minute)
			if st := e.daytonaF.state("sbx-1"); st == "started" {
				t.Errorf("a minute later the sandbox still runs with every port public")
			}
			e.runFor(10 * time.Minute)
			if n, m, open := e.daytonaF.count(), e.unsettled(t), len(e.openOrders(t)); n != 0 || m != 0 || open != 0 {
				t.Errorf("%d sandboxes, %d unsettled and %d open orders are left after eleven minutes, want none", n, m, open)
			}
			if billed := startBalance - e.balance(); billed != 0 {
				t.Errorf("billed %d for a sandbox the user never got", billed)
			}
			e.daytonaF.setStock(false)
			e.placedAt(t, `{"snapshot":"snap-1","publicPorts":[8080]}`, provApp)
		})
	}
}
