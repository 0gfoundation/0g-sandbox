package acctusage

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
)

type fakeClock struct{ t int64 }

func (c *fakeClock) Now() time.Time { return time.Unix(c.t, 0) }

type scriptedLister struct {
	frames [][]daytona.Sandbox
	calls  int
}

func (l *scriptedLister) ListSandboxes(context.Context) ([]daytona.Sandbox, error) {
	if len(l.frames) == 0 {
		return nil, nil
	}
	if l.calls >= len(l.frames) {
		return l.frames[len(l.frames)-1], nil
	}
	l.calls++
	return l.frames[l.calls-1], nil
}

type fixture struct {
	ledger  *Ledger
	lister  *scriptedLister
	clock   *fakeClock
	sampler *Sampler
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	f := &fixture{
		ledger: NewLedger(rdb),
		lister: &scriptedLister{},
		clock:  &fakeClock{},
	}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), nil)
	f.sampler.Lookup = goneGetter
	return f
}

func acct(sbID, state string) daytona.Sandbox {
	return daytona.Sandbox{
		ID:    sbID,
		State: state,
		Labels: map[string]string{
			"daytona-owner": "acct:acc-1",
			"0g-billing":    "account",
		},
	}
}

func seeded(sid string) Record {
	return Record{
		SandboxID: sid,
		OrderID:   "o-" + sid,
		AccountID: "acc-1",
		Rate:      "100:200:300",
		CPU:       2,
		MemGB:     4,
		DiskGB:    10,
	}
}

const anchor int64 = 1800000060

func runTicks(t *testing.T, f *fixture, times []int64, frames [][]daytona.Sandbox) {
	t.Helper()
	f.lister.frames = frames
	for _, ts := range times {
		f.clock.t = ts
		if err := f.sampler.Tick(context.Background()); err != nil {
			t.Fatalf("tick at %d: %v", ts, err)
		}
	}
}

func oneState(state string, n int) [][]daytona.Sandbox {
	var frames [][]daytona.Sandbox
	for i := 0; i < n; i++ {
		frames = append(frames, []daytona.Sandbox{acct("sb", state)})
	}
	return frames
}

func mustWindow(t *testing.T, f *fixture, start int64) *Window {
	t.Helper()
	w, err := f.ledger.Window(context.Background(), "sb", start)
	if err != nil {
		t.Fatalf("window %d: %v", start, err)
	}
	return w
}

func TestSamplerTable(t *testing.T) {
	cases := []struct {
		name   string
		times  []int64
		frames [][]daytona.Sandbox
		check  func(*testing.T, *fixture)
	}{
		{
			name:   "started all minute",
			times:  []int64{anchor, anchor + 15, anchor + 30, anchor + 45},
			frames: oneState("started", 4),
			check: func(t *testing.T, f *fixture) {
				w := mustWindow(t, f, anchor)
				if w.RunSecs != 60 || !w.Present || w.Closed {
					t.Errorf("want run 60 present open, got %+v", w)
				}
				rec, _ := f.ledger.Get(context.Background(), "sb")
				if rec.Closed {
					t.Error("record must stay open")
				}
			},
		},
		{
			name:  "started 20s of it",
			times: []int64{anchor, anchor + 15, anchor + 30, anchor + 45},
			frames: [][]daytona.Sandbox{
				{acct("sb", "stopped")},
				{acct("sb", "stopped")},
				{acct("sb", "started")},
				{acct("sb", "started")},
			},
			check: func(t *testing.T, f *fixture) {
				w := mustWindow(t, f, anchor)
				if w.RunSecs != 30 {
					t.Errorf("want run 30 (the two started samples), got %+v", w)
				}
				if !w.Present {
					t.Error("must be present")
				}
			},
		},
		{
			name:   "stopped",
			times:  []int64{anchor, anchor + 15},
			frames: oneState("stopped", 2),
			check: func(t *testing.T, f *fixture) {
				w := mustWindow(t, f, anchor)
				if w.RunSecs != 0 || !w.Present || w.Closed {
					t.Errorf("want run 0 present open, got %+v", w)
				}
			},
		},
		{
			name:   "archived",
			times:  []int64{anchor, anchor + 15},
			frames: oneState("archived", 2),
			check: func(t *testing.T, f *fixture) {
				w := mustWindow(t, f, anchor)
				if w.RunSecs != 0 || !w.Present {
					t.Errorf("archived is present not running, got %+v", w)
				}
			},
		},
		{
			name:  "deleted mid-window",
			times: []int64{anchor, anchor + 15, anchor + 30, anchor + 45},
			frames: [][]daytona.Sandbox{
				{acct("sb", "started")},
				{acct("sb", "started")},
				{},
				{},
			},
			check: func(t *testing.T, f *fixture) {
				w := mustWindow(t, f, anchor)
				if !w.Closed {
					t.Error("window must be closed")
				}
				if w.RunSecs != 30 {
					t.Errorf("want the seconds before deletion, got %+v", w)
				}
				rec, _ := f.ledger.Get(context.Background(), "sb")
				if !rec.Closed {
					t.Error("record must be closed after vanish")
				}
			},
		},
		{
			name:   "provider down 3 minutes, started before and after",
			times:  []int64{anchor, anchor + 195},
			frames: [][]daytona.Sandbox{{acct("sb", "started")}, {acct("sb", "started")}},
			check: func(t *testing.T, f *fixture) {
				for _, off := range []int64{60, 120} {
					w := mustWindow(t, f, anchor+off)
					if w.RunSecs != 60 || !w.Present {
						t.Errorf("window +%d: want run 60 present, got %+v", off, w)
					}
				}
				w := mustWindow(t, f, anchor+180)
				if w.RunSecs != 15 {
					t.Errorf("resumed window has one sample: want run 15, got %+v", w)
				}
			},
		},
		{
			name:   "provider down, stopped after",
			times:  []int64{anchor, anchor + 195},
			frames: [][]daytona.Sandbox{{acct("sb", "started")}, {acct("sb", "stopped")}},
			check: func(t *testing.T, f *fixture) {
				for _, off := range []int64{60, 120, 180} {
					w := mustWindow(t, f, anchor+off)
					if w.RunSecs != 0 {
						t.Errorf("window +%d: want run 0, got %+v", off, w)
					}
					if !w.Present {
						t.Errorf("window +%d: want present", off)
					}
				}
			},
		},
		{
			name:   "7h backlog keeps only the last 6h of unsent windows",
			times:  []int64{anchor, anchor + 7*3600},
			frames: [][]daytona.Sandbox{{acct("sb", "started")}, {acct("sb", "started")}},
			check: func(t *testing.T, f *fixture) {
				now := anchor + 7*3600
				from := now - int64(WindowHold.Seconds())
				if _, err := f.ledger.Window(context.Background(), "sb", anchor); err == nil {
					t.Error("the 7h-old window must be dropped")
				}
				ws, err := f.ledger.QueuedWindows(context.Background(), from, now)
				if err != nil {
					t.Fatal(err)
				}
				if len(ws) < 59 {
					t.Errorf("want about one hour of kept gap windows, got %d", len(ws))
				}
				for _, w := range ws {
					if w.Start < from {
						t.Errorf("window %d kept past the 6h hold", w.Start)
					}
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
				t.Fatal(err)
			}
			runTicks(t, f, tc.times, tc.frames)
			tc.check(t, f)
		})
	}
}

type recordingAlerter struct {
	mu    sync.Mutex
	kinds []string
}

func (a *recordingAlerter) Notify(_ context.Context, kind alert.Kind, _ alert.Severity, _ string, _ map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, string(kind))
}

func (a *recordingAlerter) snapshot() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.kinds...)
}

func labelledAdoptable(id string, labels map[string]string, sealed bool) daytona.Sandbox {
	if labels == nil {
		labels = map[string]string{}
	}
	return daytona.Sandbox{ID: id, State: "started", CPU: 2, Memory: 4, Disk: 10, Labels: labels}
}

func TestSamplerAdoptsLabelledSandboxWithNoRecord(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	sb := labelledAdoptable("sb-ad", map[string]string{
		"daytona-owner": "acct:acc-9", "0g-billing": "account",
		"0g-order": "o-ad", "0g-principal": "p1", "0g-key": "0xk", "0g-rate": "1000:2000:3000",
	}, false)
	f.lister.frames = [][]daytona.Sandbox{{sb}}
	f.clock.t = anchor

	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec, err := f.ledger.Get(context.Background(), "sb-ad")
	if err != nil {
		t.Fatalf("no ledger record was built for the labelled sandbox: %v", err)
	}
	if rec.OrderID != "o-ad" || rec.AccountID != "acc-9" || rec.Principal != "p1" || rec.KeyID != "0xk" {
		t.Errorf("adopted record identity: %+v", rec)
	}
	if rec.Rate != "1000:2000:3000" || rec.CPU != 2 || rec.MemGB != 4 || rec.DiskGB != 10 {
		t.Errorf("adopted record spec: %+v", rec)
	}
	w, err := f.ledger.Window(context.Background(), "sb-ad", anchor)
	if err != nil || w.RunSecs != TickIntervalSeconds || !w.Present {
		t.Errorf("adopted sandbox must be reported from the next window: %v %v", w, err)
	}
	if got := alerter.snapshot(); len(got) != 0 {
		t.Errorf("a clean adoption must not alert, got %v", got)
	}
}

func TestSamplerAdoptionMalformedLabelsAlertsAndContinues(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	bad := labelledAdoptable("sb-bad", map[string]string{
		"daytona-owner": "acct:acc-9", "0g-billing": "account", "0g-principal": "p1",
	}, false)
	good := labelledAdoptable("sb-good", map[string]string{
		"daytona-owner": "acct:acc-9", "0g-billing": "account",
		"0g-order": "o-good", "0g-rate": "1:2:3",
	}, false)
	f.lister.frames = [][]daytona.Sandbox{{bad, good}}
	f.clock.t = anchor
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatalf("a malformed adoption must not fail the tick: %v", err)
	}
	if _, err := f.ledger.Get(context.Background(), "sb-bad"); err == nil {
		t.Error("a sandbox with malformed labels must not get a record")
	}
	if got := alerter.snapshot(); len(got) == 0 {
		t.Error("a malformed adoption must alert")
	} else if len(got) > 1 {
		t.Errorf("one alert for the malformed sandbox, got %v", got)
	}
	if _, err := f.ledger.Window(context.Background(), "sb-good", anchor); err != nil {
		t.Errorf("the healthy sandbox must still be sampled: %v", err)
	}
}

func TestLedgerCreateWithRetry(t *testing.T) {
	rec := seeded("sb-r")
	t.Run("success on the first attempt", func(t *testing.T) {
		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		ledger := NewLedger(rdb)
		if err := ledger.CreateWithRetry(context.Background(), rec, 3, time.Millisecond); err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.Get(context.Background(), "sb-r"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("retries while the store fails", func(t *testing.T) {
		rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1})
		ledger := NewLedger(rdb)
		start := time.Now()
		if err := ledger.CreateWithRetry(context.Background(), rec, 3, 25*time.Millisecond); err == nil {
			t.Fatal("a persistently failing store must return an error")
		}
		elapsed := time.Since(start)
		if elapsed < 50*time.Millisecond {
			t.Errorf("Create must be retried with backoff, elapsed %v", elapsed)
		}
	})
}

func TestSamplerDeleteIntentEmitsFinalClosedWindow(t *testing.T) {
	f := newFixture(t)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor, anchor + 15}, oneState("started", 2))

	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil {
		t.Fatal(err)
	}
	rec.DeleteIntent = true
	if err := f.ledger.Save(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor + 30, anchor + 45, anchor + 60, anchor + 120},
		[][]daytona.Sandbox{{}, {}, {}, {}})

	w := mustWindow(t, f, anchor)
	if w.RunSecs != 30 || !w.Closed {
		t.Errorf("the delete window must carry the seconds sampled before it and closed, got %+v", w)
	}
	if _, err := f.ledger.Window(context.Background(), "sb", anchor+60); err == nil {
		t.Error("no item may follow the closed window")
	}
	if _, err := f.ledger.Window(context.Background(), "sb", anchor+120); err == nil {
		t.Error("no item may follow the closed window")
	}
}

func TestSamplerOneListCallPerTick(t *testing.T) {
	f := newFixture(t)
	var frames [][]daytona.Sandbox
	sbs := []daytona.Sandbox{}
	for i := 0; i < 160; i++ {
		sbs = append(sbs, acct("chain-"+string(rune('a'+i%26))+string(rune('0'+i/26)), "started"))
	}
	data := sbs[:160]
	_ = data
	for i := 0; i < 40; i++ {
		s := acct("acct-sb", "started")
		s.ID = "acct-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
		sbs = append(sbs, s)
		if err := f.ledger.Create(context.Background(), seeded(s.ID)); err != nil {
			t.Fatal(err)
		}
	}
	frames = append(frames, sbs)
	f.lister.frames = frames
	f.clock.t = anchor
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.lister.calls != 1 {
		t.Errorf("one tick must make exactly one list call, got %d", f.lister.calls)
	}
}

func TestSamplerOneBadLedgerRecordAffectsOnlyItself(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	if err := rdb.Set(context.Background(), ledgerKeyPrefix+"sb-bad", "not json", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.ZAdd(context.Background(), ledgerIndexKey, redis.Z{Score: 1, Member: "sb-bad"}).Err(); err != nil {
		t.Fatal(err)
	}
	f := &fixture{ledger: NewLedger(rdb), lister: &scriptedLister{}, clock: &fakeClock{}}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zaptest.NewLogger(t), nil)
	if err := f.ledger.Create(context.Background(), seeded("sb-good")); err != nil {
		t.Fatal(err)
	}
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-good", "started")}}
	f.clock.t = anchor
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatalf("one bad record must not fail the tick: %v", err)
	}
	w, err := f.ledger.Window(context.Background(), "sb-good", anchor)
	if err != nil {
		t.Fatalf("the healthy sandbox must still be sampled: %v", err)
	}
	if w.SandboxID != "sb-good" || w.RunSecs != 15 {
		t.Errorf("the healthy sandbox must still be sampled, got %+v", w)
	}
}

func TestSamplerClosedOrderEmitsNoFurtherWindow(t *testing.T) {
	f := newFixture(t)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	closedOrderKey(t, f, "o-sb", "sb", anchor)
	runTicks(t, f, []int64{anchor, anchor + 15}, oneState("started", 2))
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil {
		t.Fatal(err)
	}
	rec.DeleteIntent = true
	if err := f.ledger.Save(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	destroying := func(n int) (frames [][]daytona.Sandbox) {
		for i := 0; i < n; i++ {
			frames = append(frames, []daytona.Sandbox{acct("sb", "destroying")})
		}
		return frames
	}
	runTicks(t, f, []int64{anchor + 60, anchor + 75, anchor + 90, anchor + 105, anchor + 120}, destroying(5))

	w := mustWindow(t, f, anchor)
	if w.RunSecs != 30 || !w.Closed {
		t.Errorf("one closed item carrying the seconds sampled before the delete, got %+v", w)
	}
	if _, err := f.ledger.Window(context.Background(), "sb", anchor+60); err == nil {
		t.Error("no item may follow the closed window")
	}
	if _, err := f.ledger.Window(context.Background(), "sb", anchor+120); err == nil {
		t.Error("no item may follow the closed window")
	}
	rec, err = f.ledger.Get(context.Background(), "sb")
	if err != nil || !rec.Closed {
		t.Errorf("the record must stay closed: %+v %v", rec, err)
	}
	v, err := f.ledger.rdb.Get(context.Background(), orderKeyPrefix+"o-sb").Result()
	if err != nil || !strings.Contains(v, `"state":"closed"`) {
		t.Errorf("the order key must still say closed, got %q %v", v, err)
	}
}

func closedOrderKey(t *testing.T, f *fixture, order string, sbID string, closedAt int64) {
	t.Helper()
	raw := `{"order_id":"` + order + `","sandbox_id":"` + sbID + `","state":"closed","closed_at":` + fmtInt(closedAt) + `}`
	if err := f.ledger.rdb.Set(context.Background(), orderKeyPrefix+order, raw, 0).Err(); err != nil {
		t.Fatal(err)
	}
}

func TestSamplerDoesNotAdoptAClosedOrderAfterRetire(t *testing.T) {
	f := newFixture(t)
	if err := f.ledger.Create(context.Background(), seeded("sb")); err != nil {
		t.Fatal(err)
	}
	closedOrderKey(t, f, "o-sb", "sb", anchor-3600)
	runTicks(t, f, []int64{anchor, anchor + 15}, oneState("started", 2))
	rec, err := f.ledger.Get(context.Background(), "sb")
	if err != nil {
		t.Fatal(err)
	}
	rec.DeleteIntent = true
	if err := f.ledger.Save(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor + 30, anchor + 45}, [][]daytona.Sandbox{{}, {}})
	rec, err = f.ledger.Get(context.Background(), "sb")
	if err != nil || !rec.Closed {
		t.Fatalf("record must be closed after the intent: %+v %v", rec, err)
	}
	if err := f.ledger.RetireRecord(context.Background(), "sb"); err != nil {
		t.Fatal(err)
	}
	destroyingOrder := func() []daytona.Sandbox {
		sb := labelledAdoptable("sb", map[string]string{
			"daytona-owner": "acct:acc-1", "0g-billing": "account", "0g-order": "o-sb",
			"0g-rate": "1000:2000:3000",
		}, false)
		sb.State = "destroying"
		return []daytona.Sandbox{sb}
	}
	runTicks(t, f, []int64{anchor + 3600}, [][]daytona.Sandbox{destroyingOrder()})
	if _, err := f.ledger.Get(context.Background(), "sb"); err == nil {
		t.Error("a sandbox of a closed order must never be adopted once its record retired")
	}
	v, err := f.ledger.rdb.Get(context.Background(), orderKeyPrefix+"o-sb").Result()
	if err != nil || !strings.Contains(v, `"state":"closed"`) {
		t.Errorf("the closed order key must stay closed, got %q %v", v, err)
	}
}

func TestSamplerAlertsWhenAClosedOrdersSandboxIsStillListed(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
	sb := labelledAdoptable("sb-listed", map[string]string{
		"daytona-owner": "acct:acc-9", "0g-billing": "account", "0g-order": "o-old",
		"0g-rate": "1000:2000:3000", "0g-principal": "p1", "0g-key": "0xk",
	}, false)
	f.lister.frames = [][]daytona.Sandbox{{sb}}
	f.clock.t = anchor
	closedOrderKey(t, f, "o-old", "sb-listed", anchor-15*60)
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := alerter.snapshot()
	found := false
	for _, k := range got {
		if k == "acctusage_closed_order_listed" {
			found = true
		}
	}
	if !found {
		t.Errorf("a closed order's sandbox listed ten minutes after closing must alert, got %v", got)
	}
}

func fmtInt(v int64) string { return strconv.FormatInt(v, 10) }

func TestSamplerAdoptionRejectsBrokenLabels(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
	}{
		{"empty account id", map[string]string{
			"daytona-owner": "acct:", "0g-billing": "account", "0g-order": "o-x", "0g-rate": "1:2:3"}},
		{"wallet owner", map[string]string{
			"daytona-owner": "0xW", "0g-billing": "account", "0g-order": "o-x", "0g-rate": "1:2:3"}},
		{"missing rate", map[string]string{
			"daytona-owner": "acct:acc-9", "0g-billing": "account", "0g-order": "o-x"}},
		{"rate not three integers", map[string]string{
			"daytona-owner": "acct:acc-9", "0g-billing": "account", "0g-order": "o-x", "0g-rate": "1:2"}},
		{"rate not numeric", map[string]string{
			"daytona-owner": "acct:acc-9", "0g-billing": "account", "0g-order": "o-x", "0g-rate": "1:x:3"}},
		{"negative rate", map[string]string{
			"daytona-owner": "acct:acc-9", "0g-billing": "account", "0g-order": "o-x", "0g-rate": "1:-2:3"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			alerter := &recordingAlerter{}
			f.sampler = NewSampler(f.ledger, f.lister, f.clock, zap.NewNop(), alerter)
			f.lister.frames = [][]daytona.Sandbox{{labelledAdoptable("sb-bad", tc.labels, false)}}
			f.clock.t = anchor
			if err := f.sampler.Tick(context.Background()); err != nil {
				t.Fatalf("a broken label must not fail the tick: %v", err)
			}
			if _, err := f.ledger.Get(context.Background(), "sb-bad"); err == nil {
				t.Error("a sandbox with broken labels must not get a record")
			}
			if _, err := f.ledger.Window(context.Background(), "sb-bad", anchor); err == nil {
				t.Error("nothing may be reported for a sandbox with broken labels")
			}
			if got := alerter.snapshot(); len(got) == 0 {
				t.Error("a broken label must alert")
			}
		})
	}
}

func TestSamplerDoesNotAdoptAnInFlightOrder(t *testing.T) {
	f := newFixture(t)
	alerter := &recordingAlerter{}
	observed, logs := observerLogs()
	f.sampler = NewSampler(f.ledger, f.lister, f.clock, observed, alerter)
	if err := f.ledger.rdb.Set(context.Background(), orderKeyPrefix+"o-mid",
		`{"order_id":"o-mid","state":"inflight"}`, 0).Err(); err != nil {
		t.Fatal(err)
	}
	sb := labelledAdoptable("sb-mid", map[string]string{
		"daytona-owner": "acct:acc-9", "0g-billing": "account",
		"0g-order": "o-mid", "0g-principal": "p1", "0g-key": "0xk", "0g-rate": "1000:2000:3000",
	}, false)
	f.lister.frames = [][]daytona.Sandbox{{sb}}
	f.clock.t = anchor
	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ledger.Get(context.Background(), "sb-mid"); err == nil {
		t.Error("a tick in the middle of a create must not adopt the sandbox")
	}
	for _, e := range logs() {
		if strings.Contains(e, "adopted") {
			t.Errorf("a mid-create tick must log no adoption error, saw %q", e)
		}
	}
	if got := alerter.snapshot(); len(got) != 0 {
		t.Errorf("a mid-create tick must not alert, got %v", got)
	}
	if err := f.ledger.CreateWithRetry(context.Background(), Record{
		SandboxID: "sb-mid", OrderID: "o-mid", AccountID: "acc-9", Rate: "1000:2000:3000", CPU: 2, MemGB: 4, DiskGB: 10,
	}, 3, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	recs, err := f.ledger.Records(context.Background())
	if err != nil || len(recs) != 1 {
		t.Fatalf("one record after the handler's write, got %v %+v", err, recs)
	}
}

func TestLedgerCreateKeepsExistingWindowBookkeeping(t *testing.T) {
	f := newFixture(t)
	if err := f.ledger.Create(context.Background(), seeded("sb-keep")); err != nil {
		t.Fatal(err)
	}
	runTicks(t, f, []int64{anchor, anchor + 15}, oneState("started", 2))
	before, err := f.ledger.Get(context.Background(), "sb-keep")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.ledger.Create(context.Background(), seeded("sb-keep")); err != nil {
		t.Fatal(err)
	}
	after, err := f.ledger.Get(context.Background(), "sb-keep")
	if err != nil {
		t.Fatal(err)
	}
	if after.LastWindow != before.LastWindow || after.LastSampleAt != before.LastSampleAt ||
		after.LastWindowOpen != before.LastWindowOpen || after.Closed != before.Closed {
		t.Errorf("the handler's write must not overwrite the record's window bookkeeping: %+v then %+v", before, after)
	}
	if _, err := f.ledger.Window(context.Background(), "sb-keep", anchor); err != nil {
		t.Error("the sampled window must survive the handler's write")
	}
}

func observerLogs() (*zap.Logger, func() []string) {
	core, logs := observer.New(zap.ErrorLevel)
	return zap.New(core), func() (out []string) {
		for _, e := range logs.All() {
			out = append(out, e.Message)
		}
		return out
	}
}
