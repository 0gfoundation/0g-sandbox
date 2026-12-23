package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type k3SnapStore struct {
	Store
	failSnapshot bool
}

var errK3StoreDown = errors.New("k3: store down")

func (s k3SnapStore) UsageSnapshot(ctx context.Context, providerAppID string, windowStart int64, orderIDs, sandboxIDs []string) (*snapshot, error) {
	if s.failSnapshot {
		return nil, errK3StoreDown
	}
	return s.Store.UsageSnapshot(ctx, providerAppID, windowStart, orderIDs, sandboxIDs)
}

func k3Logs(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zap.WarnLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	t.Cleanup(undo)
	return logs
}

func (f *httpUsageFixture) postBadSignature(body map[string]any) int {
	f.t.Helper()
	other, _ := crypto.GenerateKey()
	return f.postAs("prov-1", other, body)
}

func (f *httpUsageFixture) postFrom(appID string, body map[string]any) int {
	f.t.Helper()
	key, _ := crypto.GenerateKey()
	return f.postAs(appID, key, body)
}

func (f *httpUsageFixture) postAs(appID string, key *ecdsa.PrivateKey, body map[string]any) int {
	f.t.Helper()
	f.nonceSeq++
	raw, _ := json.Marshal(body)
	headers, err := appauth.SignWithNonce(key, appID, "broker-1", http.MethodPost, "/v1/usage", raw, nil, f.br.Now(), fmt.Sprintf("%032x", f.nonceSeq))
	if err != nil {
		f.t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "/v1/usage", bytes.NewReader(raw))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestRefusedReportsAlertInTheThirdMinuteWithoutAnAcceptedOne(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	var later time.Duration
	f.br.Now = func() time.Time { return time.Now().Add(later) }
	body := acctJSON{"window_start": alignedNow() - 60, "window_end": alignedNow(), "items": []acctJSON{}}
	refused := func(times int) {
		t.Helper()
		for range times {
			if code := f.postBadSignature(body); code != 401 {
				t.Fatalf("a bad signature answered %d, want 401", code)
			}
		}
	}
	check := func(when string, warnings, alerts int) {
		t.Helper()
		if got := logs.FilterMessageSnippet("refused").Len(); got != warnings {
			t.Fatalf("%s: %d warnings, want %d", when, got, warnings)
		}
		if got := rec.ofKind(alert.KindProviderReportsRefused); len(got) != alerts {
			t.Fatalf("%s: %d alerts, want %d", when, len(got), alerts)
		}
	}
	refused(20)
	check("twenty bad reports in one minute, which anybody can send in a provider's name", 1, 0)
	later += time.Minute
	refused(1)
	if code, _ := f.post(body); code != 200 {
		t.Fatalf("a good report answered %d, want 200", code)
	}
	later += time.Minute
	refused(20)
	check("the provider's own report came through in between", 3, 0)
	later += time.Minute
	refused(1)
	check("the second minute without an accepted report", 4, 0)
	later += time.Minute
	refused(1)
	check("the third minute without an accepted report", 5, 1)
	later += time.Minute
	refused(1)
	check("still refused", 6, 1)
	first := logs.FilterMessageSnippet("refused").All()[0].ContextMap()
	if first["status"] != int64(401) || first["app"] != "prov-1" {
		t.Fatalf("the warning does not name the app id and the status: %v", first)
	}
	details := rec.ofKind(alert.KindProviderReportsRefused)[0].Details
	if details["app"] != "prov-1" || details["error"] == nil {
		t.Fatalf("the alert does not name the app id and the error: %v", details)
	}
}

func TestAReportFromAFastClockLeavesAWarning(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	body := acctJSON{"window_start": alignedNow() + 60, "window_end": alignedNow() + 120, "items": []acctJSON{}}
	if code, _ := f.post(body); code != http.StatusTooEarly {
		t.Fatalf("a minute that is not over answered %d, want 425", code)
	}
	warns := logs.FilterMessageSnippet("refused").All()
	if len(warns) != 1 || warns[0].ContextMap()["status"] != int64(http.StatusTooEarly) {
		t.Fatalf("a provider whose clock runs ahead leaves no trace: %v", warns)
	}
}

func TestARefusalNobodyWaitedForLeavesAWarning(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	ctx, hangUp := context.WithCancel(context.Background())
	hangUp()
	f.br.noteReportRefusal(ctx, "prov-1", http.StatusServiceUnavailable, errLookupTimedOut)
	if got := logs.FilterMessageSnippet("refused").Len(); got != 1 {
		t.Fatalf("a provider that hung up before its answer left %d warnings, want 1", got)
	}
}

func TestAStoppedProviderWarnsOnlyWhileItHasOpenOrders(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	if applied, err := f.store.StopListing(context.Background(), "prov-1", "0xadmin", "operator asked", 1); err != nil || !applied {
		t.Fatal(applied, err)
	}
	refused := func() int {
		f.br.reportRefusalLogged = nil
		before := logs.FilterMessageSnippet("refused").Len()
		f.br.noteReportRefusal(context.Background(), "prov-1", http.StatusUnauthorized, nil)
		return logs.FilterMessageSnippet("refused").Len() - before
	}
	if got := refused(); got != 1 {
		t.Fatalf("a provider that left with open orders: %d warnings, want 1", got)
	}
	if _, err := f.store.db.Exec(`UPDATE orders SET state='closed'`); err != nil {
		t.Fatal(err)
	}
	if got := refused(); got != 0 {
		t.Fatalf("anybody can warn in the name of a provider that is gone: %d warnings", got)
	}
}

func TestAStrangersRefusedReportDoesNotFillTheLog(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	body := acctJSON{"window_start": alignedNow() - 60, "window_end": alignedNow(), "items": []acctJSON{}}
	if code := f.postFrom("prov-stranger", body); code != 401 {
		t.Fatalf("a stranger answered %d, want 401", code)
	}
	if warns := logs.FilterMessageSnippet("refused").All(); len(warns) != 0 {
		t.Fatalf("a stranger filled the log: %d warnings", len(warns))
	}
	if got := rec.ofKind(alert.KindProviderReportsRefused); len(got) != 0 {
		t.Fatalf("a stranger raised %d alerts", len(got))
	}
}

func TestAReportThatCannotBeStoredLeavesAWarning(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	f.br.Store = k3SnapStore{Store: f.store, failSnapshot: true}
	body := acctJSON{"window_start": alignedNow() - 60, "window_end": alignedNow(), "items": []acctJSON{}}
	code, _ := f.post(body)
	if code != 500 {
		t.Fatalf("a broken store answered %d, want 500", code)
	}
	warns := logs.FilterMessageSnippet("refused").All()
	if len(warns) != 1 {
		t.Fatalf("%d warnings for a 500, want 1", len(warns))
	}
	if warns[0].ContextMap()["status"] != int64(500) {
		t.Fatalf("the warning does not name the status: %v", warns[0].ContextMap())
	}
}

func TestTheRefusalWarningComesBackAfterTheWindow(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	oldEvery := reportRefusalLogEvery
	reportRefusalLogEvery = 20 * time.Millisecond
	t.Cleanup(func() { reportRefusalLogEvery = oldEvery })
	body := acctJSON{"window_start": alignedNow() - 60, "window_end": alignedNow(), "items": []acctJSON{}}
	f.postBadSignature(body)
	f.postBadSignature(body)
	if warns := logs.FilterMessageSnippet("refused").All(); len(warns) != 1 {
		t.Fatalf("%d warnings inside the window, want 1", len(warns))
	}
	time.Sleep(40 * time.Millisecond)
	f.postBadSignature(body)
	if warns := logs.FilterMessageSnippet("refused").All(); len(warns) != 2 {
		t.Fatalf("%d warnings after the window, want 2", len(warns))
	}
}

func TestASuspensionAlertsOnceWhileItStays(t *testing.T) {
	f := newHTTPUsageFixture(t)
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	suspend := func() {
		w := CheckWrite{URL: l.URL, Owner: l.Owner, Rate: l.Rate, BrokerAppID: "broker-1",
			State: ListingSuspended, Suspended: true, Note: notePriceRange, CheckedAt: 1, Snaps: []SnapshotSize{}}
		current, err := f.store.GetListing(context.Background(), "prov-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.WriteCheck(context.Background(), "prov-1", current.Version, w); err != nil {
			t.Fatal(err)
		}
		if !current.Suspended {
			f.br.alertSuspendedOnce("prov-1", notePriceRange)
		}
	}
	suspend()
	got := rec.ofKind(alert.KindListingSuspended)
	if len(got) != 1 {
		t.Fatalf("%d suspension alerts, want 1", len(got))
	}
	if got[0].Details["app"] != "prov-1" || got[0].Details["note"] != notePriceRange {
		t.Fatalf("the alert does not name the app and the note: %v", got[0].Details)
	}
	suspend()
	if got := rec.ofKind(alert.KindListingSuspended); len(got) != 1 {
		t.Fatalf("a second alert while still suspended: %d", len(got))
	}
}
