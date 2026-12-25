package acctbroker

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

func TestAnotherSignerIsKeptThroughARestart(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	secondKey, err := f.newKey()
	if err != nil {
		t.Fatal(err)
	}
	f.clk.Set(verified.Add(2 * time.Minute))
	f.res.set("prov-1", scriptIdentity{signer: f.signerOf(secondKey), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	if _, err := f.br.resolveAnew("prov-1"); err != nil {
		t.Fatal(err)
	}
	wantSigner := strings.ToLower(f.signerOf(secondKey).Hex())
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		var row string
		f.store.db.QueryRow(`SELECT signer FROM app_identities WHERE app_id='prov-1'`).Scan(&row)
		if row == wantSigner {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	f.clk.Step(time.Minute)
	f.outage()
	f.reopen()
	f.clk.Step(time.Hour)
	if code := f.postReportAs(f.br.Now().Unix()/60*60-60, false, secondKey); code != http.StatusOK {
		var row string
		f.store.db.QueryRow(`SELECT signer FROM app_identities WHERE app_id='prov-1'`).Scan(&row)
		t.Fatalf("the report of the new signer after a restart: %d, want 200; stored signer %s", code, row)
	}
	if code := f.postReportAs(f.br.Now().Unix()/60*60-120, false, f.provKey); code != http.StatusUnauthorized {
		t.Fatalf("the report of the old signer after a restart: %d, want 401", code)
	}
}

func TestOtherPinsAreKeptThroughARestart(t *testing.T) {
	f := newKnownOutage(t)
	sideResolver, err := appauth.NewStaticResolver("broker-1=" + f.br.SignerAddress.Hex())
	if err != nil {
		t.Fatal(err)
	}
	cert, leaf := selfSignedCert(t, "the provider's new certificate")
	moved := httptest.NewUnstartedServer(testProviderHandler(&fakeProviderServer{appID: "prov-1"}, sideResolver, newTestNonceStore(), t))
	moved.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	moved.StartTLS()
	t.Cleanup(moved.Close)
	newPin := pinOf(t, leaf)
	if newPin == f.pin {
		t.Fatal("the new certificate has the old pin")
	}
	verified := f.warm(t)
	f.clk.Set(verified.Add(2 * time.Minute))
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{newPin}, expires: f.br.Now().Add(time.Hour)})
	if _, err := f.br.resolveAnew("prov-1"); err != nil {
		t.Fatal(err)
	}
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	l.URL = strings.Replace(moved.URL, "127.0.0.1", "localhost", 1)
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	f.clk.Step(time.Minute)
	f.outage()
	f.reopen()
	f.clk.Step(time.Hour)
	row := ""
	if err := f.store.db.QueryRow(`SELECT tls_pins FROM app_identities WHERE app_id='prov-1'`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	code, body := f.userCall(t, http.MethodGet, "/api/sandbox/sbx-1", nil)
	if code != http.StatusOK {
		t.Fatalf("the get of a sandbox through the new pins after a restart: %d %s; stored pins %s", code, body, row)
	}
}

func TestALookupThatFailedOnceIsNotBegunAgainTooSoon(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("the first report of the outage: %d", code)
	}
	calls := f.res.calls.Load()
	f.clk.Step(time.Second)
	if code := f.postReply(2, f.provKey); code != http.StatusOK {
		t.Fatalf("a report one second after a failed lookup: %d", code)
	}
	if again := f.res.calls.Load(); again != calls {
		t.Fatalf("a report one second after a failed lookup began %d more lookups", again-calls)
	}
	f.clk.Step(6 * time.Second)
	if code := f.postReply(3, f.provKey); code != http.StatusOK {
		t.Fatalf("a report six seconds after the failure: %d", code)
	}
	if again := f.res.calls.Load(); again != calls+1 {
		t.Fatalf("a report six seconds after the failure began %d lookups, want 1", again-calls)
	}
}

func TestANoIsForgottenInTheTableToo(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.failWith("prov-1", notVerifiedWordOfTheDay())
	if code := f.postReply(1, f.provKey); code != http.StatusUnauthorized {
		t.Fatalf("the report of a no: %d", code)
	}
	f.outage()
	f.clk.Step(time.Minute)
	if code := f.postReply(2, f.provKey); code != http.StatusServiceUnavailable {
		t.Fatalf("a report after the no, with every lookup failing: %d, want 503", code)
	}
	f.reopen()
	f.clk.Step(time.Hour)
	if code := f.postReply(3, f.provKey); code != http.StatusServiceUnavailable {
		t.Fatalf("a report after a restart on a no the table forgot to drop: %d, want 503", code)
	}
}
