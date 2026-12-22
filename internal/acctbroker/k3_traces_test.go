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

func TestARefusedReportLeavesOneWarningAndAnAlertAtTheThird(t *testing.T) {
	logs := k3Logs(t)
	f := newHTTPUsageFixture(t)
	rec := &d10Alerter{}
	f.br.SetAlerter(rec)
	oldEvery := reportRefusalLogEvery
	reportRefusalLogEvery = time.Hour
	t.Cleanup(func() { reportRefusalLogEvery = oldEvery })

	body := acctJSON{"window_start": alignedNow() - 60, "window_end": alignedNow(), "items": []acctJSON{}}
	if code := f.postBadSignature(body); code != 401 {
		t.Fatalf("bad signature answered %d, want 401", code)
	}
	if code := f.postBadSignature(body); code != 401 {
		t.Fatalf("bad signature answered %d, want 401", code)
	}
	warns := logs.FilterMessageSnippet("refused").All()
	if len(warns) != 1 {
		t.Fatalf("%d warnings for two refusals in one minute, want 1", len(warns))
	}
	if warns[0].ContextMap()["status"] != int64(401) {
		t.Fatalf("the warning does not name the status: %v", warns[0].ContextMap())
	}
	if warns[0].ContextMap()["app"] != "prov-1" {
		t.Fatalf("the warning does not name the app id: %v", warns[0].ContextMap())
	}
	if got := rec.ofKind(alert.KindProviderReportsRefused); len(got) != 0 {
		t.Fatalf("%d alerts after two refusals, want none", len(got))
	}
	if code := f.postBadSignature(body); code != 401 {
		t.Fatalf("bad signature answered %d, want 401", code)
	}
	refused := rec.ofKind(alert.KindProviderReportsRefused)
	if len(refused) != 1 {
		t.Fatalf("%d alerts at the third refusal in a row, want 1", len(refused))
	}
	if refused[0].Details["app"] != "prov-1" {
		t.Fatalf("the alert does not name the app id: %v", refused[0].Details)
	}
	if _, ok := refused[0].Details["error"]; !ok {
		t.Fatalf("the alert does not carry the error: %v", refused[0].Details)
	}
	warns = logs.FilterMessageSnippet("refused").All()
	if len(warns) != 1 {
		t.Fatalf("%d warnings after three refusals in one minute, want 1", len(warns))
	}

	if code, _ := f.post(body); code != 200 {
		t.Fatalf("a good report answered %d, want 200", code)
	}
	if code := f.postBadSignature(body); code != 401 {
		t.Fatalf("bad signature answered %d, want 401", code)
	}
	if code := f.postBadSignature(body); code != 401 {
		t.Fatalf("bad signature answered %d, want 401", code)
	}
	if got := rec.ofKind(alert.KindProviderReportsRefused); len(got) != 1 {
		t.Fatalf("an accepted report did not reset the refusal count: %d alerts", len(got))
	}
	if code := f.postBadSignature(body); code != 401 {
		t.Fatalf("bad signature answered %d, want 401", code)
	}
	if got := rec.ofKind(alert.KindProviderReportsRefused); len(got) != 2 {
		t.Fatalf("the third refusal after a reset raised %d alerts, want a second one", len(got))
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
	f.br.suspendListing(context.Background(), *l, "owner moved")
	got := rec.ofKind(alert.KindListingSuspended)
	if len(got) != 1 {
		t.Fatalf("%d suspension alerts, want 1", len(got))
	}
	if got[0].Details["app"] != "prov-1" || got[0].Details["note"] != "owner moved" {
		t.Fatalf("the alert does not name the app and the note: %v", got[0].Details)
	}
	f.br.suspendListing(context.Background(), *l, "owner moved")
	if got := rec.ofKind(alert.KindListingSuspended); len(got) != 1 {
		t.Fatalf("a second alert while still suspended: %d", len(got))
	}
	current, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	current.State = ListingListed
	if err := f.store.UpsertListing(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	f.br.suspendListing(context.Background(), *current, "rate outside the range")
	if got := rec.ofKind(alert.KindListingSuspended); len(got) != 2 {
		t.Fatalf("a fresh suspension raised %d alerts, want a second one", len(got))
	}
}
