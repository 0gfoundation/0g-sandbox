package acctbroker

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func operatorLogs(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.WarnLevel)
	zap.ReplaceGlobals(zap.New(core))
	t.Cleanup(func() {
		core, again := observer.New(zapcore.WarnLevel)
		zap.ReplaceGlobals(zap.New(core))
		_ = again
	})
	return logs
}

func countLines(logs *observer.ObservedLogs, words string) int {
	n := 0
	for _, line := range logs.All() {
		if strings.Contains(line.Message, words) {
			n++
		}
	}
	return n
}

func TestGoingByALastIdentityWritesItsLines(t *testing.T) {
	oldLine, oldAlert := knownLineAfter, knownAlertAfter
	knownLineAfter, knownAlertAfter = 100*time.Millisecond, 10*time.Hour
	t.Cleanup(func() { knownLineAfter, knownAlertAfter = oldLine, oldAlert })
	logs := operatorLogs(t)
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("a report during the outage: %d", code)
	}
	if got := countLines(logs, "goes by the last identity"); got != 0 {
		t.Fatalf("the first outage second already wrote %d lines", got)
	}
	f.clk.Step(200 * time.Millisecond)
	if code := f.postReply(2, f.provKey); code != http.StatusOK {
		t.Fatalf("the second report of the outage: %d", code)
	}
	if got := countLines(logs, "goes by the last identity"); got != 1 {
		t.Fatalf("%d lines say the broker goes by a last identity, want 1", got)
	}
	f.clk.Step(time.Minute)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	if code := f.postReply(3, f.provKey); code != http.StatusOK {
		t.Fatalf("the report after the outage: %d", code)
	}
	if got := countLines(logs, "goes by the current identity"); got != 1 {
		t.Fatalf("%d lines end the time of going by a last identity, want 1", got)
	}
	ended := false
	for _, line := range logs.All() {
		if strings.Contains(line.Message, "goes by the current identity") {
			ended = true
			for _, field := range line.Context {
				if field.Key == "went_by_last_for" && strings.Contains(field.String, "m") {
					ended = true
				}
			}
		}
	}
	if !ended {
		t.Fatal("the end line does not say how long the broker went by the last identity")
	}
}

func TestAFailureOfAFewSecondsWritesNoLine(t *testing.T) {
	oldLine, oldAlert := knownLineAfter, knownAlertAfter
	knownLineAfter, knownAlertAfter = 10*time.Second, 10*time.Hour
	t.Cleanup(func() { knownLineAfter, knownAlertAfter = oldLine, oldAlert })
	logs := operatorLogs(t)
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("a report during the outage: %d", code)
	}
	f.clk.Step(2 * time.Second)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	if code := f.postReply(2, f.provKey); code != http.StatusOK {
		t.Fatalf("the report after a few seconds of outage: %d", code)
	}
	if got := countLines(logs, "goes by the last identity"); got != 0 {
		t.Fatalf("a failure of a few seconds wrote %d lines", got)
	}
}

func TestALongOutageRaisesIdentityUnverified(t *testing.T) {
	oldLine, oldAlert, oldEvery := knownLineAfter, knownAlertAfter, knownAlertEvery
	knownLineAfter, knownAlertAfter, knownAlertEvery = 100*time.Millisecond, 300*time.Millisecond, 10*time.Hour
	t.Cleanup(func() { knownLineAfter, knownAlertAfter, knownAlertEvery = oldLine, oldAlert, oldEvery })
	f := newKnownOutage(t)
	rec := &recordingAlerter{}
	f.br.SetAlerter(rec)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("a report during the outage: %d", code)
	}
	f.clk.Step(200 * time.Millisecond)
	if code := f.postReply(2, f.provKey); code != http.StatusOK {
		t.Fatalf("the second report of the outage: %d", code)
	}
	if early := rec.ofKind(alert.KindIdentityUnverified); len(early) != 0 {
		t.Fatalf("%d identity_unverified alerts before its time", len(early))
	}
	f.clk.Step(200 * time.Millisecond)
	if code := f.postReply(3, f.provKey); code != http.StatusOK {
		t.Fatalf("the third report of the outage: %d", code)
	}
	alerts := rec.ofKind(alert.KindIdentityUnverified)
	if len(alerts) != 1 {
		t.Fatalf("%d identity_unverified alerts, want 1", len(alerts))
	}
	details := alerts[0].details
	if apps, _ := details["apps"].([]string); len(apps) != 1 || apps[0] != "prov-1" {
		t.Fatalf("the alert names %+v as the apps", details["apps"])
	}
	if details["error"] == "" || details["error"] == nil {
		t.Fatalf("the alert carries no last error: %+v", details)
	}
	if details["day_over"] != verified.Add(f.br.identityMaxAge()) {
		t.Fatalf("the alert says the day is over at %v, want %v", details["day_over"], verified.Add(f.br.identityMaxAge()))
	}
	f.clk.Step(30 * time.Minute)
	if code := f.postReply(4, f.provKey); code != http.StatusOK {
		t.Fatalf("a later report of the same outage: %d", code)
	}
	if again := rec.ofKind(alert.KindIdentityUnverified); len(again) != 1 {
		t.Fatalf("%d identity_unverified alerts within the hour, want 1", len(again))
	}
}

func TestRestartInTheMiddleOfTheOutageWritesItsOwnLines(t *testing.T) {
	oldLine, oldAlert := knownLineAfter, knownAlertAfter
	knownLineAfter, knownAlertAfter = 100*time.Millisecond, 10*time.Hour
	t.Cleanup(func() { knownLineAfter, knownAlertAfter = oldLine, oldAlert })
	logs := operatorLogs(t)
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	f.reopen()
	f.clk.Step(time.Hour)
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("a report of the restarted broker during the outage: %d", code)
	}
	f.clk.Step(200 * time.Millisecond)
	if code := f.postReply(2, f.provKey); code != http.StatusOK {
		t.Fatalf("the second report of the restarted broker: %d", code)
	}
	if got := countLines(logs, "goes by the last identity"); got != 1 {
		t.Fatalf("%d lines of the restarted broker say it goes by a last identity, want 1", got)
	}
	f.clk.Step(time.Minute)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	if code := f.postReply(3, f.provKey); code != http.StatusOK {
		t.Fatalf("the report after the outage: %d", code)
	}
	if got := countLines(logs, "goes by the current identity"); got != 1 {
		t.Fatalf("%d lines end the outage of the restarted broker, want 1", got)
	}
	_ = operatorLogs
}
