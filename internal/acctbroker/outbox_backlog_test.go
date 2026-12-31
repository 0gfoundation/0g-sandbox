package acctbroker

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"net/http"
)

func TestB9UnsentCreateAbandonsAtOnceAndMovesOn(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	gw := &b9Gateway{}
	gw.script = func(c b9Call) (int, []byte, error) {
		if c.listing.AppID == "prov-1" {
			return 0, nil, fmt.Errorf("%w: dial refused", ErrRequestUnsent)
		}
		return http.StatusOK, []byte(`{"id":"sbx-second","cpu":2,"memory":4,"disk":10}`), nil
	}
	f.br.ProviderGateway = gw
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	if gw.createsTo("prov-2") != 1 {
		t.Fatal("the unsent create did not move on to the second candidate")
	}
	orders, _ := f.store.ListOrdersByAccount(context.Background(), "acc-1")
	if len(orders) != 2 {
		t.Fatalf("want two orders, got %+v", orders)
	}
	for _, o := range orders {
		if o.ProviderAppID == "prov-1" && o.State != OrderAbandoned {
			t.Fatalf("the unsent candidate's order must be abandoned at once: %+v", o)
		}
	}
	forwards, _ := f.store.ListPlacingForwards(context.Background())
	if len(forwards) != 0 {
		t.Fatalf("the abandoned order is repeated by the reaper: %+v", forwards)
	}
	cl := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = cl.Now
	setLimit(t, &reaperQuietAfter, 100*time.Millisecond)
	cl.advance(time.Second)
	if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gw.createsTo("prov-1"); got != 1 {
		t.Fatalf("a create was repeated at the first provider after its order was abandoned: %d", got)
	}
}

func TestL1FChargesWaitingKindConstant(t *testing.T) {
	if KindAccountChargesWaiting != alert.Kind("account_charges_waiting") {
		t.Fatalf("kind constant = %s, want account_charges_waiting", KindAccountChargesWaiting)
	}
}

func TestL1IABigBacklogGoesOutBesideAnAccountThatHangs(t *testing.T) {
	oldCall := reportCallTimeout
	reportCallTimeout = 60 * time.Millisecond
	t.Cleanup(func() { reportCallTimeout = oldCall })
	for _, atOnce := range []int{2, 8} {
		now := int64(1800000000 / 60 * 60)
		clock := func() time.Time { return time.Unix(now, 0) }
		svc := l1Service(clock)
		store, br := l1Broker(t, []string{"acc-1", "acc-2"}, svc, alert.Nop{}, clock)
		br.ReportCallsAtOnce = atOnce
		br.ReportItemsPerCall = 3
		svc.hang["acc-1"] = true
		l1ReportMinute(t, br, now-1200, "acc-1")
		for m := int64(1); m <= 5; m++ {
			l1ReportMinute(t, br, now-m*60, "acc-2")
		}
		if err := br.DrainOutbox(context.Background(), 100); err == nil {
			t.Fatal("a pass with a hanging account should report the failure")
		}
		if got := l1Pending(t, store, "acc-2"); got != 0 {
			t.Fatalf("%d at once: acc-2 still has %d minutes", atOnce, got)
		}
		calls := map[string]int{}
		for _, c := range svc.calls() {
			calls[c[0].AccountID]++
		}
		if calls["acc-1"] != 1 || calls["acc-2"] != 5 {
			t.Fatalf("%d at once: calls %v, want one for the account that hangs and five for the other", atOnce, calls)
		}
	}
}
