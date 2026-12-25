package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type knownAlertRecorder struct {
	mu     sync.Mutex
	events []alert.Entry
}

func (r *knownAlertRecorder) Notify(_ context.Context, kind alert.Kind, sev alert.Severity, message string, details map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, alert.Entry{Kind: kind, Severity: sev, Message: message, Details: details})
}

func (r *knownAlertRecorder) snapshot() []alert.Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]alert.Entry(nil), r.events...)
}

func (r *knownAlertRecorder) count(kind alert.Kind) int {
	n := 0
	for _, e := range r.snapshot() {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func knownNotifyFixture(t *testing.T, lineAfter time.Duration) (*attestorIdentity, *knownStubLookup, *moveClock, *observer.ObservedLogs, *knownAlertRecorder) {
	t.Helper()
	signer := common.HexToAddress("0x1111111111111111111111111111111111111111")
	identity, _, lookup, clock := knownIdentityFixture(t, signer)
	identitySetDuration(t, identity, "knownMaxAge", 24*time.Hour)
	identitySetDuration(t, identity, "knownWaitLimit", 40*time.Millisecond)
	identitySetDuration(t, identity, "knownRetryLimit", 10*time.Millisecond)
	identitySetDuration(t, identity, "lineAfter", lineAfter)
	identitySetDuration(t, identity, "alertAfter", time.Hour)
	identitySetDuration(t, identity, "alertEvery", time.Hour)
	core, logs := observer.New(zapcore.WarnLevel)
	identitySetLogger(t, identity, zap.New(core))
	recorder := &knownAlertRecorder{}
	identitySetAlerter(t, identity, recorder)
	return identity, lookup, clock, logs, recorder
}

func identitySetLogger(t *testing.T, a *attestorIdentity, logger *zap.Logger) {
	t.Helper()
	field := reflectField(t, a, "log")
	reflectNewAt(t, field).Set(reflect.ValueOf(logger))
}

func identitySetAlerter(t *testing.T, a *attestorIdentity, alerter alert.Alerter) {
	t.Helper()
	field := reflectField(t, a, "alerter")
	reflectNewAt(t, field).Set(reflect.ValueOf(alerter))
}

func countLogs(logs *observer.ObservedLogs, needle string) int {
	n := 0
	for _, entry := range logs.All() {
		if strings.Contains(entry.Message, needle) {
			n++
		}
	}
	return n
}

func TestKnownWritesTheTwoLinesAndTheHourlyAlert(t *testing.T) {
	identity, lookup, clock, logs, recorder := knownNotifyFixture(t, 5*time.Second)
	verifiedAt := clock.Now()
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup.setErr(errors.New("tapp away"))
	expireCachedLease(t)

	clock.Move(2 * time.Second)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := countLogs(logs, "last verified identity"); got != 0 {
		t.Fatalf("a failure of two seconds must write no line yet, got %d", got)
	}

	clock.Move(10 * time.Second)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := countLogs(logs, "begins"); got != 1 {
		t.Fatalf("one line when the provider begins to go by the remembered identity, got %d", got)
	}

	clock.Move(30 * time.Second)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := countLogs(logs, "begins"); got != 1 {
		t.Fatalf("the begin line must be written once per episode, got %d", got)
	}

	clock.Move(59 * time.Minute)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := recorder.count(alert.KindIdentityUnverified); got != 0 {
		t.Fatalf("before the hour no alert, got %d", got)
	}

	clock.Move(1 * time.Hour)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := recorder.count(alert.KindIdentityUnverified); got != 1 {
		t.Fatalf("an hour into the outage one alert, got %d", got)
	}
	first := recorder.snapshot()[0]
	if first.Severity != alert.SeverityWarning {
		t.Errorf("the alert must be a warning, got %s", first.Severity)
	}
	if app, _ := first.Details["app"].(string); app != "broker" {
		t.Errorf("the alert must name the app, got %v", first.Details["app"])
	}
	if lastErr, _ := first.Details["last_error"].(string); !strings.Contains(lastErr, "tapp away") {
		t.Errorf("the alert must carry the last error, got %v", first.Details["last_error"])
	}
	if dayOver, _ := first.Details["day_over_at"].(int64); dayOver != verifiedAt.Add(24*time.Hour).Unix() {
		t.Errorf("the alert must name when the day is over, got %v want %d", first.Details["day_over_at"], verifiedAt.Add(24*time.Hour).Unix())
	}

	clock.Move(30 * time.Minute)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := recorder.count(alert.KindIdentityUnverified); got != 1 {
		t.Fatalf("at most one alert an hour, got %d", got)
	}

	clock.Move(40 * time.Minute)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := recorder.count(alert.KindIdentityUnverified); got != 2 {
		t.Fatalf("an hour after the first alert the next one, got %d", got)
	}

	expireCachedLease(t)
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: common.HexToAddress("0x1111111111111111111111111111111111111111"),
		RegisteredAt: 100, TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(time.Second)})
	clock.Move(5 * time.Minute)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := countLogs(logs, "ends"); got != 1 {
		t.Fatalf("one line when the episode ends, got %d", got)
	}
	if got := countLogs(logs, "begins"); got != 1 {
		t.Fatalf("the begin line must stay at one, got %d", got)
	}
}

func TestKnownWritesNoLineForAShortFailure(t *testing.T) {
	identity, lookup, clock, logs, recorder := knownNotifyFixture(t, time.Minute)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	lookup.setErr(errors.New("tapp away"))
	expireCachedLease(t)
	clock.Move(3 * time.Second)
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	expireCachedLease(t)
	lookup.setIdentity(&tee.AppIdentity{AppID: "broker", Signer: common.HexToAddress("0x1111111111111111111111111111111111111111"),
		RegisteredAt: 100, TLSPins: []string{"aabb"}, ExpiresAt: time.Now().Add(time.Second)})
	if _, err := callKnown(t, identity, context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(logs.All()); got != 0 {
		t.Fatalf("a short failure of a few seconds must write no line at all, got %d: %v", got, logs.All())
	}
	if got := len(recorder.snapshot()); got != 0 {
		t.Fatalf("a short failure of a few seconds must raise no alert, got %d", got)
	}
}
