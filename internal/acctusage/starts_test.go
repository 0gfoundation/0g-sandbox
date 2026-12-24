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
		{name: "a start came in and was sent meanwhile",
			after: func(s *Starts, _ int) { s.Sent("sb-1", s.Began()) },
			want:  []string{"sb-2|stop_asked"}},
		{name: "a start came in meanwhile and still waits for its turn",
			after: func(s *Starts, _ int) { s.Began() },
			want:  []string{"sb-1|stop_asked", "sb-2|stop_asked"}},
		{name: "a start came in meanwhile and was refused",
			after: func(s *Starts, _ int) { s.Sent("sb-1", s.Began())() },
			want:  []string{"sb-1|stop_asked", "sb-2|stop_asked"}},
		{name: "of two starts that came in meanwhile one was refused",
			after: func(s *Starts, _ int) {
				refused := s.Sent("sb-1", s.Began())
				s.Sent("sb-1", s.Began())
				refused()
			},
			want: []string{"sb-2|stop_asked"}},
		{name: "a start came in before the report went out and was sent meanwhile",
			before: func(s *Starts) int { return s.Began() },
			after:  func(s *Starts, began int) { s.Sent("sb-1", began) },
			want:   []string{"sb-1|stop_asked", "sb-2|stop_asked"}},
		{name: "a start was sent before the report went out",
			before: func(s *Starts) int { began := s.Began(); s.Sent("sb-1", began); return began },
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

// Whoever sends a start takes back the stop that waits after it has noted the
// start. So a stop out of an answer is either there by then or left out.
func TestAStartAndTheStopOfAnAnswerDoNotCross(t *testing.T) {
	starts := &Starts{}
	starts.reportGoesOut()
	began, queueing, queued, over := starts.Began(), make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		over <- starts.answered("sb-1", func() error {
			close(queueing)
			time.Sleep(20 * time.Millisecond)
			close(queued)
			return nil
		})
	}()
	<-queueing
	starts.Sent("sb-1", began)
	select {
	case <-queued:
	default:
		t.Error("the start did not wait until the stop was queued")
	}
	if err := <-over; err != nil {
		t.Fatal(err)
	}
	if err := starts.answered("sb-1", func() error { t.Error("the stop of an old answer was queued"); return nil }); err != nil {
		t.Fatal(err)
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

func TestTheRefusalOfAnOlderStartLeavesTheNewerOneNoted(t *testing.T) {
	starts := &Starts{}
	older := starts.Sent("sb-1", starts.Began())
	starts.reportGoesOut()
	newer := starts.Sent("sb-1", starts.Began())
	older()
	queued := 0
	queue := func() error { queued++; return nil }
	if err := starts.answered("sb-1", queue); err != nil || queued != 0 {
		t.Fatalf("queued %d stops of an old answer: %v", queued, err)
	}
	newer()
	if err := starts.answered("sb-1", queue); err != nil || queued != 1 {
		t.Fatalf("queued %d stops once no start was left: %v", queued, err)
	}
}
