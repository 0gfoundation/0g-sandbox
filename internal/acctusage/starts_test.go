package acctusage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func startedAccountSandboxes(ids ...string) []daytona.Sandbox {
	var out []daytona.Sandbox
	for _, id := range ids {
		out = append(out, daytona.Sandbox{ID: id, State: "started", Labels: map[string]string{"0g-billing": "account", "0g-order": "o-" + id, "daytona-owner": "acct:acc-1"}})
	}
	return out
}

// The broker's answer is about the moment it read its orders. A start that it
// sends after that crosses the answer, and the stop in it is not for the start.
func TestAStopInAnAnswerIsNotForAStartTakenOnAfterTheReportWentOut(t *testing.T) {
	const answer = `{"sandboxes":{"sb-1":{"verdict":"stop","reason":"stop_asked"},"sb-2":{"verdict":"stop","reason":"stop_asked"}}}`
	for _, c := range []struct {
		name   string
		before func(s *Starts) (began int)
		after  func(s *Starts, began int)
		want   []string
	}{
		{name: "no start", want: []string{"sb-1|stop_asked", "sb-2|stop_asked"}},
		{name: "a start came in and was taken on meanwhile",
			after: func(s *Starts, _ int) { s.Took("sb-1", s.Began(), func() {}) },
			want:  []string{"sb-2|stop_asked"}},
		{name: "a start came in meanwhile and is still under way, or was refused",
			after: func(s *Starts, _ int) { s.Began() },
			want:  []string{"sb-1|stop_asked", "sb-2|stop_asked"}},
		{name: "a start came in before the report went out and was taken on meanwhile",
			before: func(s *Starts) int { return s.Began() },
			after:  func(s *Starts, began int) { s.Took("sb-1", began, func() {}) },
			want:   []string{"sb-1|stop_asked", "sb-2|stop_asked"}},
		{name: "a start was over before the report went out",
			before: func(s *Starts) int { began := s.Began(); s.Took("sb-1", began, func() {}); return began },
			want:   []string{"sb-1|stop_asked", "sb-2|stop_asked"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			starts, began := &Starts{}, 0
			broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if c.after != nil {
					c.after(starts, began)
				}
				w.Write([]byte(answer)) //nolint:errcheck
			}))
			t.Cleanup(broker.Close)
			f := newReporterFixture(t, broker.URL)
			f.reporter.deps.Starts = starts
			f.lister.frames = [][]daytona.Sandbox{startedAccountSandboxes("sb-1", "sb-2")}
			for _, id := range []string{"sb-1", "sb-2"} {
				if err := f.ledger.AddWindow(context.Background(), seededWindow(id, anchor, 60, false)); err != nil {
					t.Fatal(err)
				}
			}
			f.clock.t = anchor + 120
			if c.before != nil {
				began = c.before(starts)
			}
			if err := f.reporter.ReportOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := f.stops.snapshot()
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Fatalf("queued %v, want %v", got, c.want)
			}

			f.stops.calls = nil
			c.after = nil
			for _, id := range []string{"sb-1", "sb-2"} {
				if err := f.ledger.AddWindow(context.Background(), seededWindow(id, anchor+60, 60, false)); err != nil {
					t.Fatal(err)
				}
			}
			f.clock.t = anchor + 180
			if err := f.reporter.ReportOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := f.stops.snapshot(); len(got) != 2 {
				t.Fatalf("the next report brings the word of now, queued %v", got)
			}
		})
	}
}

func TestAStartAndTheStopOfAnAnswerDoNotCross(t *testing.T) {
	starts := &Starts{}
	starts.reportGoesOut()
	began, dropping, dropped := starts.Began(), make(chan struct{}), make(chan struct{})
	go starts.Took("sb-1", began, func() {
		close(dropping)
		time.Sleep(20 * time.Millisecond)
		close(dropped)
	})
	<-dropping
	if err := starts.answered("sb-1", func() error { t.Error("the stop of an old answer was queued"); return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dropped:
	default:
		t.Error("the answer did not wait until the stop that waited had been taken back")
	}
	failed := errors.New("the store is down")
	if err := starts.answered("sb-2", func() error { return failed }); !errors.Is(err, failed) {
		t.Errorf("a stop that could not be queued: %v", err)
	}
	starts.reportGoesOut()
	if len(starts.since) != 0 {
		t.Errorf("still noted: %v", starts.since)
	}
}
