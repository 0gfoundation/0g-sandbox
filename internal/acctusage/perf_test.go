package acctusage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func perfSandboxes(n int) []daytona.Sandbox {
	sbs := make([]daytona.Sandbox, 0, n)
	for i := 0; i < n; i++ {
		sbs = append(sbs, acct("chain-sb", "started"))
		sbs[len(sbs)-1].ID = "chain-" + string(rune('a'+i%26)) + string(rune('0'+i/26%26))
		sbs[len(sbs)-1].Labels = map[string]string{"daytona-owner": "0xU"}
	}
	for i := 0; i < 40; i++ {
		s := acct("acct-sb", "started")
		s.ID = "acct-" + string(rune('a'+i%26)) + string(rune('0'+i/26%26))
		sbs = append(sbs, s)
	}
	return sbs
}

func TestPerformanceFixture_SamplerOneListCallPerTick(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 40; i++ {
		sid := "acct-" + string(rune('a'+i%26)) + string(rune('0'+i/26%26))
		if err := f.ledger.Create(context.Background(), seeded(sid)); err != nil {
			t.Fatal(err)
		}
	}
	f.lister.frames = [][]daytona.Sandbox{perfSandboxes(160)}
	f.clock.t = anchor
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.lister.calls != 1 {
		t.Errorf("one tick over 200 sandboxes must make exactly one Daytona list call, got %d", f.lister.calls)
	}
}

func TestPerformanceFixture_OneReportRequestPerWindow(t *testing.T) {
	fb := newFakeBroker(t)
	f := newReporterFixture(t, fb.srv.URL)
	f.lister.frames = [][]daytona.Sandbox{perfSandboxes(160)}
	for i := 0; i < 40; i++ {
		sid := "acct-" + string(rune('a'+i%26)) + string(rune('0'+i/26%26))
		if err := f.ledger.Create(context.Background(), seeded(sid)); err != nil {
			t.Fatal(err)
		}
		w := seededWindow(sid, anchor, 60, false)
		if err := f.ledger.AddWindow(context.Background(), w); err != nil {
			t.Fatal(err)
		}
		w2 := seededWindow(sid, anchor+60, 30, false)
		if err := f.ledger.AddWindow(context.Background(), w2); err != nil {
			t.Fatal(err)
		}
	}
	f.clock.t = anchor + 180

	if err := f.reporter.ReportOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := fb.calls()
	if len(calls) != 2 {
		t.Fatalf("40 account sandboxes over 2 closed windows must make exactly one request per window, got %d", len(calls))
	}
	var items int
	for _, c := range calls {
		var body map[string]any
		if err := json.Unmarshal(c.body, &body); err != nil {
			t.Fatal(err)
		}
		items += len(body["items"].([]any))
	}
	if items != 80 {
		t.Errorf("want 40 items per window, got %d", items)
	}
}

func TestPerformanceFixtureNoPerSandboxDaytonaCalls(t *testing.T) {
	f := newFixture(t)
	f.lister.frames = [][]daytona.Sandbox{perfSandboxes(160), perfSandboxes(160), perfSandboxes(160), perfSandboxes(160)}
	for i := 0; i < 40; i++ {
		sid := "acct-" + string(rune('a'+i%26)) + string(rune('0'+i/26%26))
		if err := f.ledger.Create(context.Background(), seeded(sid)); err != nil {
			t.Fatal(err)
		}
	}
	for _, off := range []int64{0, 15, 30, 45} {
		f.clock.t = anchor + off
		if err := f.sampler.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if f.lister.calls != 4 {
		t.Errorf("four ticks must make exactly four list calls (one per tick), got %d", f.lister.calls)
	}
}
