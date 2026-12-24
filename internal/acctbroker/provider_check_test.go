package acctbroker

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/ethereum/go-ethereum/common"
)

type checkWorld struct {
	*e2Fixture
	web    *e3Info
	alerts *e3Alerter
	now    atomic.Int64
}

func newCheckWorld(t *testing.T) *checkWorld {
	w := &checkWorld{e2Fixture: newE2Fixture(t), web: newE3Info(), alerts: &e3Alerter{}}
	w.now.Store(time.Now().Unix())
	w.br.InfoClient, w.br.Alerter = w.web, w.alerts
	w.br.Now = func() time.Time { return time.Unix(w.now.Load(), 0) }
	w.br.ownerCacheTTL = time.Nanosecond
	return w
}

func (w *checkWorld) provider(t *testing.T, app string, admission ListingAdmission) {
	w.app(t, app, common.HexToAddress("0x"+strings.Repeat("22", 20)))
	url := "https://" + app + ".example"
	w.web.infos[url] = goodInfo()
	w.web.snaps[url] = []SnapshotSize{{Name: "node-24", State: "active", CPU: 2, MemGB: 4, DiskGB: 10}}
	e3Insert(t, w.e2Fixture, app, func(l *Listing) {
		l.Admission, l.CodeReadAt = admission, w.now.Load()
		if admission == AdmissionPending {
			l.AdmissionOwner = ""
		}
	})
	w.pass(t)
}

func (w *checkWorld) pass(t *testing.T) {
	t.Helper()
	if err := w.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (w *checkWorld) row(t *testing.T, app string) Listing {
	t.Helper()
	l, err := w.store.GetListing(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	return *l
}

func (w *checkWorld) offers(t *testing.T, app string) int {
	t.Helper()
	all, err := w.store.AllProviderSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(all[app])
}

func (a *e3Alerter) count(kind alert.Kind) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, k := range a.kinds {
		if k == string(kind) {
			n++
		}
	}
	return n
}

func TestACheckLongerThanTheTimeToSaveIsStored(t *testing.T) {
	old := checkSaveLimit
	checkSaveLimit = 100 * time.Millisecond
	defer func() { checkSaveLimit = old }()
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	before := w.row(t, "prov-1").CheckedAt
	w.now.Add(60)
	slow := make(chan struct{})
	w.web.hang["https://prov-1.example"] = slow
	time.AfterFunc(300*time.Millisecond, func() { close(slow) })
	w.pass(t)
	if got := w.row(t, "prov-1").CheckedAt; got == before {
		t.Fatal("a check that took longer than the time to save is lost")
	}
}

func TestOneFailedLookupKeepsTheOffers(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	if n := w.offers(t, "prov-1"); n != 1 {
		t.Fatalf("%d offers at the start", n)
	}
	w.res.fail = true
	w.br.resolverMu.Lock()
	w.br.resolverCache = nil
	w.br.resolverMu.Unlock()
	w.pass(t)
	l := w.row(t, "prov-1")
	if n := w.offers(t, "prov-1"); n != 1 || l.State != ListingListed {
		t.Fatalf("after one failed lookup: state %s, note %q, %d offers", l.State, l.RefreshNote, n)
	}
}

func TestTheLastReadingOfTheCodeCountsForTenMinutesOnly(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.code.err = fmt.Errorf("scan down")
	for range 40 {
		w.now.Add(60)
		w.pass(t)
	}
	if l := w.row(t, "prov-1"); l.State != ListingSuspended || l.RefreshNote != noteCodeUnreadable {
		t.Fatalf("forty minutes without a reading of the code: state %s, note %q, read %d s ago", l.State, l.RefreshNote, w.now.Load()-l.CodeReadAt)
	}
}

func TestFailedLookupsPauseAProviderButKeepItsCodeApproved(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.owners.errs["prov-1"] = fmt.Errorf("chain down")
	for range 4 {
		w.now.Add(60)
		w.pass(t)
	}
	l := w.row(t, "prov-1")
	if l.State != ListingSuspended || l.Code != "provider 0.6.0" || !l.CodeApproved {
		t.Fatalf("state %s, code %q approved %v: the chain was down, the code is what it was", l.State, l.Code, l.CodeApproved)
	}
	w2 := newCheckWorld(t)
	w2.provider(t, "prov-1", AdmissionAdmitted)
	w2.res.fail = true
	w2.br.resolverCache = nil
	for range 4 {
		w2.now.Add(60)
		w2.pass(t)
	}
	l = w2.row(t, "prov-1")
	if l.State != ListingSuspended || l.Code != "provider 0.6.0" || !l.CodeApproved {
		t.Fatalf("state %s, code %q approved %v: the scan was down, the code is what it was", l.State, l.Code, l.CodeApproved)
	}
}

func TestStrangersThatHangHoldUpNobodyElse(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	release := make(chan struct{})
	for i := range 20 {
		app := fmt.Sprintf("quiet-%d", i)
		w.app(t, app, common.HexToAddress("0x"+strings.Repeat("77", 20)))
		url := "https://" + app + ".example"
		w.web.infos[url] = goodInfo()
		if err := w.store.AddStranger(context.Background(), &Listing{AppID: app,
			URL:       url,
			Owner:     "0x1",
			State:     ListingPending,
			Admission: AdmissionPending,
			CreatedAt: 1,
			UpdatedAt: 1}, maxNeverAdmitted); err != nil {
			t.Fatal(err)
		}
		if err := w.store.TouchCheckin(context.Background(), app, w.now.Load()); err != nil {
			t.Fatal(err)
		}
		w.web.hang[url] = release
	}
	strangers := make(chan struct{})
	go func() { w.br.RefreshStrangers(context.Background()); close(strangers) }()
	before := w.row(t, "prov-1").CheckedAt
	w.now.Add(600)
	first := make(chan struct{})
	go func() { w.br.RefreshListings(context.Background()); close(first) }()
	select {
	case <-first:
	case <-time.After(2 * time.Second):
		t.Fatal("the pass over the admitted providers does not end while strangers hang, so the next one cannot begin")
	}
	if got := w.row(t, "prov-1").CheckedAt; got == before {
		t.Fatal("the admitted provider was not checked")
	}
	waitFor(t, func() bool { return w.web.asked.Load() >= 1+1+int64(strangerLaneLimit) })
	time.Sleep(50 * time.Millisecond)
	if n := w.web.asked.Load(); n > 2+int64(strangerLaneLimit) {
		t.Fatalf("%d strangers are asked at once, the limit is %d", n-2, strangerLaneLimit)
	}
	close(release)
	<-strangers
	if n := w.web.asked.Load(); n != 2+20 {
		t.Fatalf("%d of 20 strangers were checked", n-2)
	}
}

func TestAProviderNobodyLetInRaisesNoAlarmAndIsNotShown(t *testing.T) {
	w := newCheckWorld(t)
	w.stranger(t, "stranger", w.now.Load())
	w.code.running = e3WrongRunning()
	w.br.checkNow(context.Background(), "stranger", "")
	if l := w.row(t, "stranger"); !l.Suspended {
		t.Fatalf("the check of the wrong code left %+v", l)
	}
	if n := w.alerts.count(alert.KindListingSuspended); n != 0 {
		t.Fatalf("%d alerts about a provider nobody ever let in", n)
	}
	raw, err := w.br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "stranger") {
		t.Fatalf("a provider nobody ever let in stands in the public price list: %s", raw)
	}
}

func TestTheNoteAboutANewOwnerStaysUntilAnAdminDecides(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.owners.owners["prov-1"] = common.HexToAddress("0x" + strings.Repeat("99", 20))
	for range 3 {
		w.now.Add(600)
		w.pass(t)
	}
	if l := w.row(t, "prov-1"); l.State != ListingPending || l.ShownNote() != noteOwnerChanged {
		t.Fatalf("state %s, note %q", l.State, l.ShownNote())
	}
}

func TestAChainThatDoesNotAnswerIsNoRefusal(t *testing.T) {
	w := newCheckWorld(t)
	w.app(t, "new-1", common.HexToAddress("0x"+strings.Repeat("33", 20)))
	w.web.infos["https://new-1.example"] = goodInfo()
	w.owners.errs["new-1"] = fmt.Errorf("chain down")
	if status, _ := w.post(t, "new-1", "https://new-1.example"); status != 503 {
		t.Fatalf("the chain is down: status %d, want 503", status)
	}
	delete(w.owners.errs, "new-1")
	if status, body := w.post(t, "new-1", "https://new-1.example"); status != 200 {
		t.Fatalf("the chain is back: status %d %v", status, body)
	}
}

func TestAScanThatDoesNotAnswerIsNoRefusal(t *testing.T) {
	w := newCheckWorld(t)
	w.app(t, "new-1", common.HexToAddress("0x"+strings.Repeat("33", 20)))
	w.res.fail = true
	if status, _ := w.post(t, "new-1", "https://new-1.example"); status != 503 {
		t.Fatalf("the scan is down: status %d, want 503", status)
	}
}

func TestTheMemoryOfRefusalsHasALimit(t *testing.T) {
	w := newCheckWorld(t)
	for i := range 3000 {
		w.owners.errs[fmt.Sprintf("n-%d", i)] = fmt.Errorf("%w: unknown", ErrAppNotVerified)
	}
	for i := range 3000 {
		w.br.ownerOfStranger(context.Background(), fmt.Sprintf("n-%d", i))
	}
	if n := len(w.br.strangerRefused); n > strangerRefusalMaxMemory {
		t.Fatalf("%d refusals are remembered, the limit is %d", n, strangerRefusalMaxMemory)
	}
}

func TestAShorterListPausesProvidersAtTheStartAndKeepsTheirOffers(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	shorter := e2ApprovedList(t)
	shorter.Releases[0].Retired = true
	w.br.Approved = shorter
	if err := w.br.RejudgeStoredCode(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l := w.row(t, "prov-1"); l.State != ListingSuspended {
		t.Fatalf("state %s", l.State)
	}
	if n := w.offers(t, "prov-1"); n != 1 {
		t.Fatalf("the start wiped the offers: %d", n)
	}
}

func TestAPanicInACheckDoesNotEndTheChecksOfThatProvider(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.br.CodeReader = nil
	func() {
		defer func() { recover() }()
		w.post(t, "prov-1", "https://prov-1.example")
	}()
	if _, held := w.br.checks["prov-1"]; held {
		t.Fatal("the provider is marked as being checked for ever")
	}
}

func waitFor(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it did not happen in time")
		}
	}
}

func (w *checkWorld) stranger(t *testing.T, app string, lastCheckin int64) {
	t.Helper()
	w.app(t, app, common.HexToAddress("0x"+strings.Repeat("77", 20)))
	url := "https://" + app + ".example"
	w.web.infos[url] = goodInfo()
	l := &Listing{AppID: app,
		URL:       url,
		Owner:     "0x1",
		State:     ListingPending,
		Admission: AdmissionPending,
		CreatedAt: 1,
		UpdatedAt: 1}
	if err := w.store.AddStranger(context.Background(), l, maxNeverAdmitted); err != nil {
		t.Fatal(err)
	}
	if err := w.store.TouchCheckin(context.Background(), app, lastCheckin); err != nil {
		t.Fatal(err)
	}
}

func TestTheQuickPassLooksOnlyAtAdmittedProvidersThatFail(t *testing.T) {
	w := newCheckWorld(t)
	for _, app := range []string{"in-order", "failing", "stopped"} {
		w.provider(t, app, AdmissionAdmitted)
	}
	w.stranger(t, "stranger", w.now.Load())
	for _, app := range []string{"failing", "stopped", "stranger"} {
		w.web.infos["https://"+app+".example"] = nil
		w.br.checkNow(context.Background(), app, "")
	}
	if _, err := w.store.StopListing(context.Background(), "stopped", "0xadmin", "too slow", w.now.Load()); err != nil {
		t.Fatal(err)
	}
	w.now.Add(60)
	if err := w.br.RefreshFailingListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	for app, looked := range map[string]bool{"in-order": false, "failing": true, "stopped": false, "stranger": false} {
		if got := w.row(t, app).CheckedAt == w.now.Load(); got != looked {
			t.Errorf("%s was looked at: %v, want %v", app, got, looked)
		}
	}
}

func TestStrangersAreCheckedOnlyWhileTheyCheckIn(t *testing.T) {
	w := newCheckWorld(t)
	now := w.now.Load()
	w.stranger(t, "alive", now-20*60)
	w.stranger(t, "gone", now-30*60)
	pass := func() {
		t.Helper()
		if err := w.br.RefreshStrangers(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	if got := w.row(t, "alive"); got.CheckedAt != now || got.State != ListingPending || got.Code == "" {
		t.Fatalf("one that checks in: checked at %d, %s, code %q", got.CheckedAt, got.State, got.Code)
	}
	if got := w.row(t, "gone"); got.CheckedAt != 0 {
		t.Fatal("one that has been silent for half an hour was checked")
	}
	w.now.Add(60)
	pass()
	if got := w.row(t, "alive"); got.CheckedAt != now {
		t.Fatal("a good one was checked again after a minute")
	}
	w.now.Add(4 * 60)
	w.web.infos["https://alive.example"] = nil
	w.store.TouchCheckin(context.Background(), "alive", w.now.Load())
	w.now.Add(6 * 60)
	pass()
	first := w.row(t, "alive")
	w.now.Add(60)
	pass()
	if got := w.row(t, "alive"); first.RefreshNote != noteUnreachable || got.CheckedAt != first.CheckedAt+60 {
		t.Fatalf("a failing one is checked every minute: note %q, %d s later", first.RefreshNote, got.CheckedAt-first.CheckedAt)
	}
}

func TestAProviderThatMovesWhileItsOldAddressHangsIsAskedAtTheNewOne(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	old, moved := "https://prov-1.example", "https://prov-1-new.example"
	hang := make(chan struct{})
	w.web.hang[old] = hang
	w.web.infos[moved] = goodInfo()
	asked := w.web.asked.Load()
	pass := make(chan struct{})
	go func() { w.br.RefreshListings(context.Background()); close(pass) }()
	waitFor(t, func() bool { return w.web.asked.Load() == asked+1 })
	if status, body := w.post(t, "prov-1", moved); status != 200 {
		t.Fatalf("the check-in during a check: %d %v", status, body)
	}
	close(hang)
	<-pass
	if l := w.row(t, "prov-1"); l.URL != moved || l.State != ListingListed || l.RefreshNote != "" {
		t.Fatalf("url %s, state %s, note %q", l.URL, l.State, l.RefreshNote)
	}
	if status, _ := w.post(t, "prov-1", moved); status != 200 {
		t.Fatal(status)
	}
	if n := w.web.asked.Load(); n != asked+3 {
		t.Fatalf("a check-in from the same place started %d checks, want 1", n-asked-2)
	}
}

func TestAnUnreachableProviderIsLookedUpAgain(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	before := w.res.calls.Load()
	w.pass(t)
	if n := w.res.calls.Load(); n != before {
		t.Fatalf("%d lookups for a provider that answers", n-before)
	}
	w.web.infos["https://prov-1.example"] = nil
	w.pass(t)
	waitFor(t, func() bool { return w.res.calls.Load() == before+1 })
	if _, err := w.br.resolveApp(context.Background(), "prov-1"); err != nil {
		t.Fatalf("the identity that still holds is gone: %v", err)
	}
}

func TestOnlyAProviderThatWasLetInRaisesAlarms(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.stranger(t, "stranger", w.now.Load())
	w.br.checkNow(context.Background(), "stranger", "")
	others := e2RunningGood()
	others.Nodes[0].Others = []string{"tool-b", "tool-a"}
	w.code.running = others
	w.now.Add(600)
	w.pass(t)
	w.br.checkNow(context.Background(), "stranger", "")
	if n := w.alerts.count(alert.KindProviderOtherApp); n != 1 {
		t.Fatalf("%d alerts about other apps, want one for the provider that was let in", n)
	}
	if d := w.alerts.detail[len(w.alerts.detail)-1]; d["other"] != "tool-a, tool-b" || d["app"] != "prov-1" {
		t.Fatalf("%v", d)
	}
	w.owners.owners["prov-1"] = common.HexToAddress("0x" + strings.Repeat("99", 20))
	w.code.running = e3WrongRunning()
	w.now.Add(600)
	w.pass(t)
	if n := w.alerts.count(alert.KindListingSuspended); n != 1 {
		t.Fatalf("%d alerts for one pause", n)
	}
	w.now.Add(600)
	w.pass(t)
	if n := w.alerts.count(alert.KindListingSuspended); n != 1 {
		t.Fatalf("%d alerts for one pause that goes on", n)
	}
}

func TestAnotherOwnerEndsTheAdmissionAndTellsTheAdminOnce(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	next := common.HexToAddress("0x" + strings.Repeat("99", 20))
	w.owners.owners["prov-1"] = next
	w.web.infos["https://prov-1.example"] = nil
	w.now.Add(600)
	w.pass(t)
	if l := w.row(t, "prov-1"); l.State != ListingPending || l.Owner != strings.ToLower(next.Hex()) || l.ShownNote() != noteUnreachable {
		t.Fatalf("%s, owner %s, note %q", l.State, l.Owner, l.ShownNote())
	}
	if n := w.alerts.count(alert.KindProviderWaits); n != 1 {
		t.Fatalf("%d alerts while the provider of the new owner does not answer, want 1", n)
	}
	w.web.infos["https://prov-1.example"] = goodInfo()
	w.now.Add(60)
	w.pass(t)
	if l := w.row(t, "prov-1"); l.State != ListingPending || l.ShownNote() != noteOwnerChanged {
		t.Fatalf("%s, note %q", l.State, l.ShownNote())
	}
	if n := w.alerts.count(alert.KindProviderWaits); n != 1 {
		t.Fatalf("%d alerts, want 1", n)
	}
	if d := w.alerts.detail[0]; d["note"] != noteOwnerChanged || d["owner"] != strings.ToLower(next.Hex()) {
		t.Fatalf("%v", d)
	}
}

func TestADroppedStrangerThatComesBackIsAnnouncedAgain(t *testing.T) {
	w := newCheckWorld(t)
	w.stranger(t, "stranger", w.now.Load())
	for range 2 {
		w.br.checkNow(context.Background(), "stranger", "")
	}
	if n := w.alerts.count(alert.KindProviderWaits); n != 1 {
		t.Fatalf("%d alerts, want 1", n)
	}
	if err := w.store.TouchCheckin(context.Background(), "stranger", w.now.Load()-8*24*3600); err != nil {
		t.Fatal(err)
	}
	if err := w.br.RefreshStrangers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := w.store.GetListing(context.Background(), "stranger"); !isNotFound(err) {
		t.Fatalf("a stranger that was silent for a week is still there: %v", err)
	}
	if status, _ := w.post(t, "stranger", "https://stranger.example"); status != 200 {
		t.Fatal(status)
	}
	if n := w.alerts.count(alert.KindProviderWaits); n != 2 {
		t.Fatalf("%d alerts, want 2", n)
	}
}

func TestAnAdminWhoStopsAProviderDuringItsCheckIsNotOverruled(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	hang := make(chan struct{})
	w.web.hang["https://prov-1.example"] = hang
	asked := w.web.asked.Load()
	pass := make(chan struct{})
	go func() { w.br.RefreshListings(context.Background()); close(pass) }()
	waitFor(t, func() bool { return w.web.asked.Load() == asked+1 })
	if ok, err := w.store.StopListing(context.Background(), "prov-1", "0xadmin", "too slow", w.now.Load()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	w.now.Add(7)
	close(hang)
	<-pass
	l := w.row(t, "prov-1")
	if l.State != ListingStopped || l.Admission != AdmissionStopped || l.ShownNote() != "too slow" || l.RefreshNote != "" || l.CheckedAt != w.now.Load() {
		t.Fatalf("%s/%s, note %q, check's note %q, checked %d s ago", l.State, l.Admission, l.ShownNote(), l.RefreshNote, w.now.Load()-l.CheckedAt)
	}
}

func TestAutoAdmissionNeedsAGoodCheckAndLeavesAStopAlone(t *testing.T) {
	w := newCheckWorld(t)
	w.br.AutoAdmit = true
	w.code.running = e3WrongRunning()
	w.provider(t, "prov-1", AdmissionPending)
	w.br.checkNow(context.Background(), "prov-1", "")
	if l := w.row(t, "prov-1"); l.Admission != AdmissionPending || l.State != ListingSuspended {
		t.Fatalf("with code that is not approved: %s, %s", l.Admission, l.State)
	}
	w.code.running = e2RunningGood()
	w.br.checkNow(context.Background(), "prov-1", "")
	l := w.row(t, "prov-1")
	decided, err := w.store.ProviderDecisions(context.Background(), "prov-1", 5)
	if err != nil || l.State != ListingListed || l.AdmissionOwner != l.Owner || len(decided) != 1 || decided[0].By != "auto" {
		t.Fatalf("after a good check: %s for %q, decisions %+v, %v", l.State, l.AdmissionOwner, decided, err)
	}
	if n := w.alerts.count(alert.KindProviderWaits); n != 0 {
		t.Fatalf("%d alerts say that it waits", n)
	}
	if _, err := w.store.StopListing(context.Background(), "prov-1", "0xadmin", "too slow", w.now.Load()); err != nil {
		t.Fatal(err)
	}
	w.br.checkNow(context.Background(), "prov-1", "")
	if l := w.row(t, "prov-1"); l.State != ListingStopped {
		t.Fatalf("a good check let in a provider that an admin has stopped: %s", l.State)
	}
}

func TestALookAtThePriceThatFailsDoesNotCount(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.web.infos["https://prov-1.example"] = nil
	for range 5 {
		w.br.refreshPrice(context.Background(), "prov-1")
	}
	if l := w.row(t, "prov-1"); l.State != ListingListed || l.RefreshNote != "" {
		t.Fatalf("five creates in a minute paused it: %s, %q", l.State, l.RefreshNote)
	}
	dearer := goodInfo()
	dearer.Rate.CPUKSecMicros++
	w.web.infos["https://prov-1.example"] = dearer
	w.br.refreshPrice(context.Background(), "prov-1")
	if l := w.row(t, "prov-1"); l.Rate != dearer.Rate {
		t.Fatalf("the new price was not taken over: %+v", l.Rate)
	}
}

type slowRegistry struct {
	answers chan common.Address
	asked   chan struct{}
}

func (r *slowRegistry) AppOwner(context.Context, string) (common.Address, error) {
	r.asked <- struct{}{}
	return <-r.answers, nil
}

func TestASlowAnswerDoesNotBringTheOldOwnerBack(t *testing.T) {
	was, is := common.HexToAddress("0x11"), common.HexToAddress("0x22")
	slow := &slowRegistry{answers: make(chan common.Address), asked: make(chan struct{}, 1)}
	now := time.Unix(1800000000, 0)
	b := &Broker{OwnerReader: slow,
		Now: func() time.Time { return now }}
	first := make(chan common.Address, 1)
	go func() {
		owner, _ := b.ownerOf(context.Background(), "prov-1", 0)
		first <- owner
	}()
	<-slow.asked
	now = now.Add(time.Second)
	b.OwnerReader = &fakeRegistry{owners: map[string]common.Address{"prov-1": is}}
	if owner, err := b.ownerOf(context.Background(), "prov-1", 0); err != nil || owner != is {
		t.Fatal(owner, err)
	}
	slow.answers <- was
	if owner := <-first; owner != is {
		t.Errorf("the question asked first is answered with %s", owner)
	}
	if owner, _ := b.ownerOf(context.Background(), "prov-1", time.Minute); owner != is {
		t.Errorf("remembered: %s", owner)
	}
}
