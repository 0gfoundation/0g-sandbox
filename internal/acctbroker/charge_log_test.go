package acctbroker_test

import (
	"context"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestADrainLogsWhatItCharged(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	_, br, client, _ := newOutboxFixture(t, 0)
	_, first := tbReportWindow(t, br, 1800000000-120, "sbx-1")
	_, second := tbReportWindow(t, br, 1800000000-60, "sbx-1")
	var want int64
	for _, it := range append(first, second...) {
		want += it.AmountMicros
	}
	before := client.Balance(first[0].AccountID)
	if err := br.DrainOutbox(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if got := before - client.Balance(first[0].AccountID); got != want || want <= 0 {
		t.Fatalf("the account paid %d micro-USD, want %d", got, want)
	}
	lines := logs.FilterMessage("usage charged").All()
	if len(lines) != 1 {
		t.Fatalf("%d lines about charges after one drain, want 1", len(lines))
	}
	line := lines[0].ContextMap()
	for field, value := range map[string]int64{"accounts": 1, "windows": 2, "micros": want,
		"oldest_window": 1800000000 - 120, "newest_window": 1800000000 - 60} {
		if line[field] != value {
			t.Fatalf("%s = %v in the line about charges, want %d: %v", field, line[field], value, line)
		}
	}
	if err := br.DrainOutbox(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if n := logs.FilterMessage("usage charged").Len(); n != 1 {
		t.Fatalf("a drain with nothing to charge added a line: %d", n)
	}
}

func TestADrainDoesNotLogWhatTheAccountDidNotTake(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	_, br, client, _ := newOutboxFixture(t, 0)
	_, items := tbReportWindow(t, br, 1800000000-60, "sbx-1")
	for _, it := range items {
		client.ForceOutcome(it.EventID, "rejected")
	}
	if err := br.DrainOutbox(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if n := logs.FilterMessage("usage charged").Len(); n != 0 {
		t.Fatalf("a window the account refused was logged as charged: %v", logs.FilterMessage("usage charged").All())
	}
}
