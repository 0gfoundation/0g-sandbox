package proxy

import (
	"context"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"net/http"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctusage"
	"go.uber.org/zap"

)

type wallClockForRace struct{ t int64 }

func (c *wallClockForRace) Now() time.Time { return time.Unix(c.t, 0) }

const anchorRace int64 = 1800000060

func TestAccountRoute_DeleteRacingASampleKeepsOneClosedWindow(t *testing.T) {
	f := newAccountRouteFixture(t, []daytona.Sandbox{labelledAccountSandbox("sb-a", "o-race")})
	if err := f.h.Account.Ledger.Create(context.Background(), acctusage.Record{
		SandboxID: "sb-a", OrderID: "o-race", AccountID: "acc-1", Rate: "1000:2000:3000", CPU: 2, MemGB: 4, DiskGB: 10,
	}); err != nil {
		t.Fatal(err)
	}
	clock := &wallClockForRace{t: anchorRace}
	sampler := acctusage.NewSampler(f.h.Account.Ledger, f.h.dtona, clock, zap.NewNop(), nil)
	sampler.OnWindowWritten = func() {
		if w := f.do(t, http.MethodDelete, "/api/sandbox/sb-a", nil, basePayload()); w.Code != http.StatusOK {
			t.Errorf("delete racing the sample: %d %s", w.Code, w.Body.String())
		}
	}
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	clock.t = anchorRace + 60
	if err := sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	w, err := f.h.Account.Ledger.Window(context.Background(), "sb-a", anchorRace)
	if err != nil {
		t.Fatalf("the sampled window: %v", err)
	}
	if w.RunSecs != acctusage.TickIntervalSeconds || !w.Closed {
		t.Errorf("one closed item carrying the seconds sampled before the delete, got %+v", w)
	}
	if _, err := f.h.Account.Ledger.Window(context.Background(), "sb-a", anchorRace+60); err == nil {
		t.Error("the delete must not leave a second version of any window")
	}
	rec, err := f.h.Account.Ledger.Get(context.Background(), "sb-a")
	if err != nil || !rec.Closed {
		t.Errorf("the record must be closed by the sampler: %+v %v", rec, err)
	}
}
