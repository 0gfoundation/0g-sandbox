package acctusage

import (
	"context"
	"testing"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
)

func TestSamplesTakeTheWindowOfTheMomentTheyAreWritten(t *testing.T) {
	f := newFixture(t)
	getter := &hangingGetter{clock: f.clock, advance: 10}
	f.sampler = samplerWithLookup(t, f, &recordingAlerter{}, getter)
	for _, id := range []string{"sb-00", "sb-01", "sb-m"} {
		rec := seeded(id)
		rec.AckedWindow = anchor
		if err := f.ledger.Create(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-00", "started"), acct("sb-01", "started")}}
	f.clock.t = anchor + 55

	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	if w, err := f.ledger.Window(context.Background(), "sb-00", anchor); err == nil {
		t.Fatalf("a tick that crosses the minute must not write the acknowledged window: %+v", w)
	}
	for _, id := range []string{"sb-00", "sb-01"} {
		if _, err := f.ledger.Window(context.Background(), id, anchor+60); err != nil {
			t.Fatalf("%s must be sampled in the window the tick crossed into, got %v", id, err)
		}
	}
	rec, err := f.ledger.Get(context.Background(), "sb-m")
	if err != nil || rec.Closed {
		t.Fatalf("the missing sandbox must stay open, got %+v %v", rec, err)
	}
}

func TestAnUnacknowledgedTickThatCrossesTheMinuteWritesIntoTheNewMinute(t *testing.T) {
	f := newFixture(t)
	getter := &hangingGetter{clock: f.clock, advance: 3}
	f.sampler = samplerWithLookup(t, f, &recordingAlerter{}, getter)
	for _, id := range []string{"sb-00", "sb-m"} {
		if err := f.ledger.Create(context.Background(), seeded(id)); err != nil {
			t.Fatal(err)
		}
	}
	f.lister.frames = [][]daytona.Sandbox{{acct("sb-00", "started")}}
	f.clock.t = anchor - 2

	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	if w, err := f.ledger.Window(context.Background(), "sb-00", anchor-WindowSeconds); err == nil {
		t.Fatalf("a tick that finishes past the minute must not write the minute it started in: %+v", w)
	}
	if _, err := f.ledger.Window(context.Background(), "sb-00", anchor); err != nil {
		t.Fatalf("the sample must land in the window of the moment it is written: %v", err)
	}
}

func TestAnAcknowledgedWindowIsNeverWrittenAgain(t *testing.T) {
	f := newFixture(t)
	f.sampler = samplerWithLookup(t, f, &recordingAlerter{}, goneGetter)
	rec := seeded("sb")
	rec.AckedWindow = anchor
	rec.LastSampleAt = anchor - 15
	rec.LastWindow = anchor - WindowSeconds
	if err := f.ledger.Create(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	f.lister.frames = [][]daytona.Sandbox{{acct("sb", "started")}}
	f.clock.t = anchor + 30

	if err := f.sampler.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	if w, err := f.ledger.Window(context.Background(), "sb", anchor); err == nil {
		t.Fatalf("an acknowledged window must not be written again: %+v", w)
	}
	if _, err := f.ledger.Window(context.Background(), "sb", anchor+WindowSeconds); err != nil {
		t.Fatalf("the tick must move on to the next window, got %v", err)
	}
}
