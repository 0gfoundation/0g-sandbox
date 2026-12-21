package acctusage

import (
	"context"
	"fmt"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestListShrinkGuardIgnoresOrdinaryDeletes(t *testing.T) {
	type setup func(t *testing.T, f *fixture)
	cases := []struct {
		name    string
		ids     []string
		intents []string
		frames  [][]daytona.Sandbox
		check   func(t *testing.T, f *fixture, alerter *recordingAlerter)
	}{
		{
			name:    "1 to 0 by delete",
			ids:     []string{"sb-00"},
			intents: []string{"sb-00"},
			frames:  [][]daytona.Sandbox{{acct("sb-00", "started")}, {}},
			check: func(t *testing.T, f *fixture, _ *recordingAlerter) {
				rec, err := f.ledger.Get(context.Background(), "sb-00")
				if err != nil || !rec.Closed {
					t.Fatalf("the tick must run the delete on the only account sandbox: %+v %v", rec, err)
				}
			},
		},
		{
			name:    "2 to 0 by delete",
			ids:     []string{"sb-00", "sb-01"},
			intents: []string{"sb-00", "sb-01"},
			frames:  [][]daytona.Sandbox{{acct("sb-00", "started"), acct("sb-01", "started")}, {}},
			check: func(t *testing.T, f *fixture, _ *recordingAlerter) {
				for _, id := range []string{"sb-00", "sb-01"} {
					rec, err := f.ledger.Get(context.Background(), id)
					if err != nil || !rec.Closed {
						t.Fatalf("the tick must run the deletes: %s %+v %v", id, rec, err)
					}
				}
			},
		},
		{
			name:    "3 to 1 by delete",
			ids:     []string{"sb-00", "sb-01", "sb-02"},
			intents: []string{"sb-01", "sb-02"},
			frames: [][]daytona.Sandbox{
				{acct("sb-00", "started"), acct("sb-01", "started"), acct("sb-02", "started")},
				{acct("sb-00", "started")},
			},
			check: func(t *testing.T, f *fixture, _ *recordingAlerter) {
				w, err := f.ledger.Window(context.Background(), "sb-00", anchor)
				if err != nil {
					t.Fatalf("window 1800000060 for sb-00: %v", err)
				}
				if w.RunSecs != 2*TickIntervalSeconds {
					t.Fatalf("the surviving sandbox must keep being sampled, got %+v", w)
				}
				rec, err := f.ledger.Get(context.Background(), "sb-00")
				if err != nil || rec.Closed {
					t.Fatalf("the surviving sandbox must stay open: %+v %v", rec, err)
				}
				for _, id := range []string{"sb-01", "sb-02"} {
					rec, err := f.ledger.Get(context.Background(), id)
					if err != nil || !rec.Closed {
						t.Fatalf("the deleted sandboxes must close: %s %+v %v", id, rec, err)
					}
				}
			},
		},
		{
			name:    "10 to 4 with six delete intents",
			ids:     []string{"sb-00", "sb-01", "sb-02", "sb-03", "sb-04", "sb-05", "sb-06", "sb-07", "sb-08", "sb-09"},
			intents: []string{"sb-04", "sb-05", "sb-06", "sb-07", "sb-08", "sb-09"},
			frames: [][]daytona.Sandbox{
				activeList(10),
				activeList(4),
			},
			check: func(t *testing.T, f *fixture, _ *recordingAlerter) {
				for i := 4; i < 10; i++ {
					id := fmt.Sprintf("sb-%02d", i)
					rec, err := f.ledger.Get(context.Background(), id)
					if err != nil || !rec.Closed {
						t.Fatalf("an intended delete must not be held by the guard: %s %+v %v", id, rec, err)
					}
				}
				for i := 0; i < 4; i++ {
					id := fmt.Sprintf("sb-%02d", i)
					rec, err := f.ledger.Get(context.Background(), id)
					if err != nil || rec.Closed {
						t.Fatalf("a still-listed sandbox must stay open: %s %+v %v", id, rec, err)
					}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			alerter := &recordingAlerter{}
			f.sampler = samplerWithLookup(t, f, alerter, goneGetter)
			for _, id := range tc.ids {
				if err := f.ledger.Create(context.Background(), seeded(id)); err != nil {
					t.Fatal(err)
				}
			}
			f.lister.frames = tc.frames
			f.clock.t = anchor
			if err := f.sampler.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			for _, id := range tc.intents {
				if err := f.ledger.MarkDeleteIntent(context.Background(), id); err != nil {
					t.Fatal(err)
				}
			}
			f.clock.t = anchor + 15
			if err := f.sampler.Tick(context.Background()); err != nil {
				t.Fatal(err)
			}
			if n := alerter.countKind("acctusage_list_shrank"); n != 0 {
				t.Fatalf("an ordinary delete must not raise the shrink alert, got %d (%v)", n, alerter.snapshot())
			}
			tc.check(t, f, alerter)
		})
	}
}

func activeList(n int) []daytona.Sandbox {
	out := make([]daytona.Sandbox, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, acct(fmt.Sprintf("sb-%02d", i), "started"))
	}
	return out
}
