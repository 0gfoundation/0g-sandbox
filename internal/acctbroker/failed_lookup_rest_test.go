package acctbroker

import (
	"crypto/ecdsa"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func (f *knownOutage) postCheckin(key *ecdsa.PrivateKey, appID, url string, i int) int {
	f.t.Helper()
	body := []byte(`{"url":"` + url + `"}`)
	headers, err := appauth.SignWithNonce(key, appID, "broker-1", http.MethodPost, "/v1/checkin", body, nil, f.clk.Now(), fmt.Sprintf("%032x", 1<<52+i))
	if err != nil {
		f.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, "/v1/checkin", strings.NewReader(string(body)))
	if err != nil {
		f.t.Fatal(err)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	f.br.Handler().ServeHTTP(rec, req)
	return rec.Code
}

func TestManyCheckinsBeginOneLookup(t *testing.T) {
	f := newKnownOutage(t)
	if code := f.postReport(f.br.Now().Unix()/60*60-60, false); code != http.StatusOK {
		t.Fatalf("warm report: %d", code)
	}
	f.clk.Step(3 * time.Minute)
	f.res.failWith("prov-1", errors.New("the scan does not answer"))
	other, _ := f.newKey()
	before := f.res.calls.Load()
	codes := map[int]int{}
	for i := range 200 {
		codes[f.postCheckin(other, "prov-1", "https://nowhere.example", i)]++
	}
	if n := f.res.calls.Load() - before; n != 1 {
		t.Fatalf("200 check-ins began %d lookups, want 1", n)
	}
	if codes[http.StatusServiceUnavailable] != 200 {
		t.Fatalf("answers while the lookup fails: %v", codes)
	}
}

func TestADefiniteNoIsRememberedFiveSecondsForWhoeverNeedsAnIdentity(t *testing.T) {
	f := newKnownOutage(t)
	if code := f.postReport(f.br.Now().Unix()/60*60-60, false); code != http.StatusOK {
		t.Fatalf("warm report: %d", code)
	}
	f.clk.Step(3 * time.Minute)
	f.res.failWith("prov-1", fmt.Errorf("%w: gone", ErrAppNotVerified))
	other, _ := f.newKey()
	before := f.res.calls.Load()
	codes := map[int]int{}
	for i := range 200 {
		codes[f.postCheckin(other, "prov-1", "https://nowhere.example", i)]++
	}
	if n := f.res.calls.Load() - before; n != 1 {
		t.Fatalf("200 check-ins after a definite no began %d lookups, want 1", n)
	}
	if codes[http.StatusUnauthorized] != 200 {
		t.Fatalf("answers to a definite no: %v", codes)
	}
	if err := f.br.identityBook().lastFailedErr("prov-1"); !errors.Is(err, ErrAppNotVerified) {
		t.Fatalf("the remembered failure hides the definite no: %v", err)
	}
}

func TestWhileTheIdentityIsCurrentNoLookupBegins(t *testing.T) {
	f := newKnownOutage(t)
	if code := f.postReport(f.br.Now().Unix()/60*60-60, false); code != http.StatusOK {
		t.Fatalf("warm report: %d", code)
	}
	other, _ := f.newKey()
	before := f.res.calls.Load()
	for i := range 200 {
		f.postCheckin(other, "prov-1", "https://nowhere.example", i)
	}
	if n := f.res.calls.Load() - before; n != 0 {
		t.Fatalf("200 check-ins with a current identity began %d lookups", n)
	}
}

func (f *knownOutage) waitLookups(t *testing.T, want int64) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if f.res.calls.Load() >= want {
			return
		}
	}
	t.Fatalf("only %d lookups began, want %d", f.res.calls.Load(), want)
}

func (f *knownOutage) waitRenewalDone(t *testing.T, appID string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		f.br.resolverMu.Lock()
		_, running := f.br.resolverCalls[appID]
		f.br.resolverMu.Unlock()
		if !running {
			return
		}
	}
	t.Fatal("the renewal of the app did not finish")
}

func TestARenewalThatFailedRestsFiveSecondsToo(t *testing.T) {
	f := newKnownOutage(t)
	if code := f.postReport(f.br.Now().Unix()/60*60-60, false); code != http.StatusOK {
		t.Fatalf("warm report: %d", code)
	}
	f.clk.Step(25 * time.Second)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin},
		expires: f.br.Now().Add(time.Hour), delay: 20 * time.Millisecond, err: errors.New("the scan does not answer")})
	before := f.res.calls.Load()
	for i := range 200 {
		if code := f.postCheckin(f.provKey, "prov-1", f.url, i); code != http.StatusOK {
			t.Fatalf("check-in %d while the identity is still current: %d", i, code)
		}
	}
	f.waitLookups(t, before+1)
	f.waitRenewalDone(t, "prov-1")
	if n := f.res.calls.Load() - before; n != 1 {
		t.Fatalf("200 check-ins began %d renewals, want 1", n)
	}
	f.clk.Step(5 * time.Second)
	f.postCheckin(f.provKey, "prov-1", f.url, 9999)
	f.waitLookups(t, before+2)
	if n := f.res.calls.Load() - before; n != 2 {
		t.Fatalf("five seconds later the renewal began %d more lookups, want 1", n-1)
	}
}

func TestTheProvidersOwnCheckinPassesAtTheFirstTryAfterTheRest(t *testing.T) {
	f := newKnownOutage(t)
	if code := f.postReport(f.br.Now().Unix()/60*60-60, false); code != http.StatusOK {
		t.Fatalf("warm report: %d", code)
	}
	f.clk.Step(3 * time.Minute)
	f.res.failWith("prov-1", errors.New("the scan does not answer"))
	other, _ := f.newKey()
	f.postCheckin(other, "prov-1", "https://nowhere.example", 0)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	f.clk.Step(10 * time.Second)
	if code := f.postCheckin(f.provKey, "prov-1", f.url, 1); code != http.StatusOK {
		t.Fatalf("the provider's own check-in after the rest: %d, want 200", code)
	}
}

func TestACreateMovesOnWithoutALookupOfItsOwn(t *testing.T) {
	f := newKnownOutage(t)
	f.addSecondApp(t)
	if _, err := f.store.ReplaceProviderSnapshots(t.Context(), "prov-2", []SnapshotSize{
		{Name: "agentdna-base", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}); err != nil {
		t.Fatal(err)
	}
	f.res.failWith("prov-1", errors.New("the scan does not answer"))
	other, _ := f.newKey()
	f.postCheckin(other, "prov-1", "https://nowhere.example", 0)
	f.br.tryLast("prov-2")
	body := []byte(`{"snapshot":"agentdna-base"}`)
	before := f.res.calls.Load()
	code, raw := f.userCall(t, http.MethodPost, "/api/sandbox", body)
	if code != http.StatusOK {
		t.Fatalf("create while one provider rests: %d %s", code, raw)
	}
	if !strings.Contains(string(raw), `"provider_app_id":"prov-2"`) {
		t.Fatalf("the create did not move on to the second provider: %s", raw)
	}
	if n := f.res.calls.Load() - before; n != 1 {
		t.Fatalf("the create began %d lookups, want only the second provider's own", n)
	}
	if f.hit("POST /api/sandbox") != 0 {
		t.Fatal("something was sent to the resting provider")
	}
}

func TestASecondAppIsAskedAtOnceWhileTheFirstOneRests(t *testing.T) {
	f := newKnownOutage(t)
	f.addSecondApp(t)
	f.res.failWith("prov-1", errors.New("the scan does not answer"))
	other, _ := f.newKey()
	f.postCheckin(other, "prov-1", "https://nowhere.example", 0)
	before := f.res.calls.Load()
	if code := f.postReportSecond(f.br.Now().Unix()/60*60-60, false); code != http.StatusOK {
		t.Fatalf("the second app's report while the first one rests: %d", code)
	}
	if n := f.res.calls.Load() - before; n != 1 {
		t.Fatalf("the second app's report began %d lookups, want only its own", n)
	}
}
