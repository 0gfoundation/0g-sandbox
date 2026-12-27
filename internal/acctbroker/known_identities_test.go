package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

func (f *knownOutage) outage() {
	f.res.failWith("prov-1", errors.New("connection refused"))
}

func (f *knownOutage) postReply(minutesBack int64, key *ecdsa.PrivateKey) int {
	f.t.Helper()
	return f.postReportAs(f.br.Now().Unix()/60*60-minutesBack*60, false, key)
}

func (f *knownOutage) postReplySecond(minutesBack int64) int {
	f.t.Helper()
	return f.postReportSecond(f.br.Now().Unix()/60*60-minutesBack*60, false)
}

func (f *knownOutage) warm(t *testing.T) time.Time {
	t.Helper()
	at := f.br.Now()
	if code := f.postReport(at.Unix()/60*60-60, false); code != http.StatusOK {
		t.Fatalf("warm report: %d", code)
	}
	f.settled()
	return at
}

// settled waits until the table says of every app what memory says of it. The
// broker answers without waiting for the table, so whoever looks into the table
// or restarts the broker has to.
func (f *knownOutage) settled() {
	f.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		rows, err := f.store.LoadAppIdentities(context.Background())
		if err != nil {
			return
		}
		book := f.br.identityBook()
		book.mu.Lock()
		same := len(rows) == len(book.apps)
		for appID, id := range book.apps {
			row, stored := rows[appID]
			same = same && stored && common.HexToAddress(row.Signer) == id.signer && samePins(row.Pins, id.pins)
		}
		book.mu.Unlock()
		if same {
			return
		}
	}
}

func (f *knownOutage) storedIdentityVerifiedAt(t *testing.T, appID string) (at int64, ok bool) {
	t.Helper()
	err := f.store.db.QueryRow(`SELECT verified_at FROM app_identities WHERE app_id = ?`, appID).Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		t.Fatalf("read app_identities: %v", err)
	}
	return at, true
}

func TestAKnownIdentityServesAReportForAlmostADay(t *testing.T) {
	knownWaitLimit = 100 * time.Millisecond
	t.Cleanup(func() { knownWaitLimit = 2 * time.Second })
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	f.clk.Set(verified.Add(23*time.Hour + 59*time.Minute))
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("report 23h59m into the outage: %d, want 200", code)
	}
	f.clk.Step(2 * time.Minute)
	if code := f.postReply(2, f.provKey); code != http.StatusServiceUnavailable {
		t.Fatalf("report a minute past the day: %d, want 503, for a known identity whose day is over is none", code)
	}
}

func TestTheDayCountsFromTheLastLookup(t *testing.T) {
	f := newKnownOutage(t)
	f.warm(t)
	f.clk.Step(10 * time.Minute)
	if _, err := f.br.resolveAnew("prov-1"); err != nil {
		t.Fatal(err)
	}
	second := f.br.Now()
	f.clk.Step(f.lease + time.Second)
	f.outage()
	f.clk.Set(second.Add(23*time.Hour + 59*time.Minute))
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("report at the last minute of the day: %d", code)
	}
	f.clk.Step(time.Minute + time.Second)
	if code := f.postReply(2, f.provKey); code != http.StatusServiceUnavailable {
		t.Fatalf("report a minute past the day: %d, want 503", code)
	}
}

func TestAKnownIdentityWaitsOnlyTwoSecondsForALookup(t *testing.T) {
	knownWaitLimit = 100 * time.Millisecond
	t.Cleanup(func() { knownWaitLimit = 2 * time.Second })
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour), delay: 750 * time.Millisecond})
	began := time.Now()
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("report on a hanging lookup: %d, want the known identity", code)
	}
	if time.Since(began) > 700*time.Millisecond {
		t.Fatalf("the report waited %s for the lookup, want at most 2 s", time.Since(began))
	}
	callsBefore := f.res.calls.Load()
	if code := f.postReply(2, f.provKey); code != http.StatusOK {
		t.Fatalf("second report on the hanging lookup: %d", code)
	}
	if f.res.calls.Load() > callsBefore+1 {
		t.Fatalf("the hanging reports began %d lookups of their own", f.res.calls.Load()-callsBefore)
	}
}

func TestASlowLookupAnswersTheFirstReportOfABroker(t *testing.T) {
	f := newKnownOutage(t)
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour), delay: 300 * time.Millisecond})
	began := time.Now()
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("first report of a broker with a slow lookup: %d, want the lookup's answer", code)
	}
	if time.Since(began) < 250*time.Millisecond {
		t.Fatal("the report did not wait for the lookup's answer")
	}
}

func TestRestartInTheMiddleOfAnOutageServesFromTheTable(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	f.reopen()
	f.clk.Step(time.Hour)
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("report after a restart in the middle of the outage: %d", code)
	}
}

func TestANotVerifiedWordEndsAKnownIdentityAlsoAfterARestart(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.failWith("prov-1", fmt.Errorf("%w: gone", ErrAppNotVerified))
	if code := f.postReply(1, f.provKey); code != http.StatusUnauthorized {
		t.Fatalf("report on a not-verified word: %d, want 401", code)
	}
	f.settled()
	if _, ok := f.storedIdentityVerifiedAt(t, "prov-1"); ok {
		t.Fatal("the not-verified word left the app's identity stored")
	}
	f.reopen()
	if code := f.postReply(2, f.provKey); code != http.StatusUnauthorized {
		t.Fatalf("report after a restart on a not-verified word: %d, want 401", code)
	}
}

func TestALookupThatBeganBeforeANotVerifiedWordIsNotRemembered(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour), delay: 300 * time.Millisecond})
	done := make(chan int, 1)
	go func() { done <- f.postReportAs(f.br.Now().Unix()/60*60-180, false, f.provKey) }()
	time.Sleep(50 * time.Millisecond)
	f.br.forgetAppIdentity("prov-1")
	<-done
	if signer := f.br.knownSigner("prov-1"); signer != "" {
		t.Fatalf("the lookup that began before the word brought back the identity %s", signer)
	}
	if _, ok := f.storedIdentityVerifiedAt(t, "prov-1"); ok {
		t.Fatal("the lookup that began before the word wrote a row")
	}
}

func TestAnotherSignerRefusesTheOldOne(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	newKey, _ := f.newKey()
	f.res.set("prov-1", scriptIdentity{signer: f.signerOf(newKey), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour)})
	if code := f.postReply(1, f.provKey); code != http.StatusUnauthorized {
		t.Fatalf("report by the old signer: %d, want 401", code)
	}
	if code := f.postReply(2, newKey); code != http.StatusOK {
		t.Fatalf("report by the new signer: %d, code", code)
	}
}

func TestTwoAppsOneHanging(t *testing.T) {
	f := newKnownOutage(t)
	f.addSecondApp(t)
	f.warm(t)
	f.warmSecond(t)
	verified := f.br.Now()
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour), delay: 500 * time.Millisecond})
	go func() { _ = f.postReply(1, f.provKey) }()
	began := time.Now()
	if code := f.postReplySecond(1); code != http.StatusOK {
		t.Fatalf("report of the second app while the first one hangs: %d", code)
	}
	if got := time.Since(began); got > 300*time.Millisecond {
		t.Fatalf("the second app's report waited %s for the first one's lookup", got)
	}
}

func TestAHundredAtOnceStartOneLookup(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.res.set("prov-1", scriptIdentity{signer: f.provSigner(), pins: []string{f.pin}, expires: f.br.Now().Add(time.Hour), delay: 150 * time.Millisecond})
	callsBefore := f.res.calls.Load()
	var wg sync.WaitGroup
	for i := range 100 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if code := f.postReply(int64(i)%55+2, f.provKey); code != http.StatusOK {
				t.Errorf("report %d: %d", i, code)
			}
		}(i)
	}
	wg.Wait()
	if f.res.calls.Load() != callsBefore+1 {
		t.Fatalf("a hundred reports began %d lookups", f.res.calls.Load()-callsBefore)
	}
}

func TestIdentityMaxAgeZeroAnswersAsToday(t *testing.T) {
	f := newKnownOutage(t)
	f.br.IdentityMaxAgeSecs = 0
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	if code := f.postReply(1, f.provKey); code != http.StatusServiceUnavailable {
		t.Fatalf("report with the limit 0: %d, want 503 as today", code)
	}
}

func TestADatabaseOfTheVersionBeforeWorks(t *testing.T) {
	f := newKnownOutage(t)
	if _, err := f.store.db.Exec(`DROP TABLE app_identities`); err != nil {
		t.Fatal(err)
	}
	f.reopen()
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	f.clk.Step(time.Hour)
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("report on a database of the version before: %d", code)
	}
}

type identityFailingStore struct{ *SQLiteStore }

func (identityFailingStore) StoreAppIdentity(ctx context.Context, appID, signer string, pins []string, verifiedAt int64) error {
	return errors.New("disk full")
}

func TestADatabaseThatCannotBeWrittenRefusesNobody(t *testing.T) {
	f := newKnownOutage(t)
	f.br.Store = identityFailingStore{f.store}
	verified := f.warm(t)
	f.clk.Set(verified.Add(f.lease + time.Second))
	f.outage()
	if code := f.postReply(1, f.provKey); code != http.StatusOK {
		t.Fatalf("report while the identity table cannot be written: %d", code)
	}
}

func TestIdentityStoreThrottle(t *testing.T) {
	f := newKnownOutage(t)
	verified := f.warm(t)
	f.clk.Step(30 * time.Second)
	if _, err := f.br.resolveAnew("prov-1"); err != nil {
		t.Fatal(err)
	}
	if at, ok := f.storedIdentityVerifiedAt(t, "prov-1"); !ok {
		t.Fatal("no stored identity")
	} else if at != verified.Unix() {
		t.Fatalf("a second lookup inside ten minutes rewrote the stored time %d != %d", at, verified.Unix())
	}
	f.clk.Step(11 * time.Minute)
	if _, err := f.br.resolveAnew("prov-1"); err != nil {
		t.Fatal(err)
	}
	at := verified.Unix()
	for deadline := time.Now().Add(5 * time.Second); at == verified.Unix() && time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		at, _ = f.storedIdentityVerifiedAt(t, "prov-1")
	}
	if at == verified.Unix() {
		t.Fatal("a lookup after ten minutes left the stored time")
	}
}
