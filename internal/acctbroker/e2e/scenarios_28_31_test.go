package e2e_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

func (e *env) duringNextReport(f func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.duringUsage = f
}

func (e *env) closedCleanly(t *testing.T, id, orderID string) {
	t.Helper()
	order, err := e.brok.store.GetOrder(t.Context(), orderID)
	if err != nil || order.State != acctbroker.OrderClosed {
		t.Errorf("the broker's order is %v %v, want closed", order.State, err)
	}
	if n := closedItems(e.items(t, id)); n < 1 {
		t.Errorf("the provider sent %d closed items, want one", n)
	}
	recs, err := e.prov.ledger.Records(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.SandboxID == id {
			t.Errorf("the provider still keeps the closed order's record: %+v", *r)
		}
	}
}

func (e *env) reportWithTickInside(t *testing.T) {
	t.Helper()
	e.clock.Advance(15 * time.Second)
	if e.clock.Now().Unix()%60 != 0 {
		t.Fatalf("the clock stands at second %d, want a full minute", e.clock.Now().Unix()%60)
	}
	e.duringNextReport(func() {
		if err := e.prov.sampler.Tick(t.Context()); err != nil {
			e.note("tick inside the report: %v", err)
		}
	})
	if err := e.prov.reporter.ReportOnce(t.Context()); err != nil {
		e.note("report: %v", err)
	}
	e.brokerPass()
}

func TestS28DeleteWhileItsMinuteIsBeingReported(t *testing.T) {
	for _, lost := range []bool{false, true} {
		e := readyEnv(t)
		id := e.placed(t, `{"snapshot":"snap-1"}`)
		orderID := e.orderOf(t, id).ID
		e.runFor(time.Minute + 45*time.Second)
		if code, out := e.user(t, http.MethodDelete, "/api/sandbox/"+id, ""); code >= 300 {
			t.Fatalf("delete: %d %v", code, out)
		}
		if lost {
			e.loseUsageAnswers.Store(1)
		}
		e.reportWithTickInside(t)
		e.runFor(10 * time.Minute)
		e.closedCleanly(t, id, orderID)
		if t.Failed() {
			for _, it := range e.items(t, id) {
				t.Logf("sent: %+v", it)
			}
			t.Fatalf("answer to the report lost: %v", lost)
		}
	}
}

func TestS29SandboxVanishesWhileItsMinuteIsBeingReported(t *testing.T) {
	for _, lost := range []bool{false, true} {
		e := readyEnv(t)
		id := e.placed(t, `{"snapshot":"snap-1"}`)
		orderID := e.orderOf(t, id).ID
		e.runFor(time.Minute + 45*time.Second)
		e.daytonaF.removeBehindTheBack(id)
		if lost {
			e.loseUsageAnswers.Store(1)
		}
		e.reportWithTickInside(t)
		e.runFor(10 * time.Minute)
		e.closedCleanly(t, id, orderID)
		if t.Failed() {
			t.Fatalf("the sandbox vanished; answer to the report lost: %v", lost)
		}
	}
}

func TestS30RestartWhileASandboxIsAbsent(t *testing.T) {
	for _, restart := range []bool{false, true} {
		e := readyEnv(t)
		id := e.placed(t, `{"snapshot":"snap-1"}`)
		e.runFor(3 * time.Minute)
		from := e.clock.Now().Unix()
		e.daytonaF.hide(id, true)
		e.daytonaF.fail(http.MethodGet, "/api/sandbox/"+id, 1<<20)
		e.runFor(30 * time.Minute)
		if restart {
			e.startProvider()
			e.runFor(30 * time.Second)
		}
		until := e.clock.Now().Unix()
		e.daytonaF.heal(http.MethodGet, "/api/sandbox/"+id)
		e.daytonaF.hide(id, false)
		e.runFor(5 * time.Minute)
		var absent int64
		for _, it := range e.items(t, id) {
			if it.Window > from && it.Window+60 <= until {
				absent += it.RunSecs
			}
		}
		if absent != 0 {
			t.Errorf("provider restarted: %v: %d run seconds billed for %d minutes in which the sandbox was not there", restart, absent, (until-from)/60)
		}
	}
}

func TestS31SandboxLosesItsLabels(t *testing.T) {
	e := readyEnv(t)
	id := e.placed(t, `{"snapshot":"snap-1"}`)
	e.runFor(2 * time.Minute)
	e.daytonaF.stripLabels(id)
	e.runFor(2 * time.Minute)
	if code, out := e.user(t, http.MethodGet, "/api/sandbox/"+id, ""); code != http.StatusOK {
		t.Errorf("its user reads the sandbox that is being billed: %d %v, want 200", code, out)
	}
	if code, out := e.user(t, http.MethodDelete, "/api/sandbox/"+id, ""); code >= 300 {
		t.Errorf("its user deletes it: %d %v", code, out)
	}
	e.runFor(10 * time.Minute)
	if n := e.daytonaF.count(); n != 0 {
		t.Errorf("the sandbox still exists at the provider ten minutes after its user deleted it")
	}
}
