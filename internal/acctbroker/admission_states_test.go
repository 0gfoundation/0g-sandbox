package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/ethereum/go-ethereum/common"
	"net/http"
	"path/filepath"
	"sync/atomic"
)

func TestWhatAnAdminSawDecidesOverAnAdmission(t *testing.T) {
	ctx := context.Background()
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	seen := w.row(t, "prov-1")
	stop := func(at int64) {
		if ok, err := w.store.StopListing(ctx, "prov-1", "0xother", "no", at); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	admit := func(seen Listing, at int64, want bool) {
		t.Helper()
		if ok, err := w.store.AdmitListing(ctx, &seen, "0xadmin", "0xnext", at); err != nil || ok != want {
			t.Fatalf("stored %v, %v, want %v", ok, err, want)
		}
	}
	stop(seen.AdmissionAt)
	admit(seen, 100, false)
	stopped := w.row(t, "prov-1")
	admit(stopped, 100, true)
	stop(200)
	admit(stopped, 300, false)
	if l := w.row(t, "prov-1"); l.State != ListingStopped {
		t.Fatalf("in the end it is %s", l.State)
	}
}

func TestAR8ThreeHundredStrangersKeepTheStoreAtTwoHundred(t *testing.T) {
	f := newE2Fixture(t)
	f.wired(t, "prov-admitted", true)
	for i := 0; i < 300; i++ {
		f.wired(t, fmt.Sprintf("storm-%03d", i), false)
	}
	var wg sync.WaitGroup
	for i := 0; i < 300; i++ {
		appID := fmt.Sprintf("storm-%03d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.post(t, appID, "https://"+appID+".example")
		}()
	}
	started := time.Now()
	if code, body := f.post(t, "prov-admitted", "https://prov-admitted.example"); code != http.StatusOK {
		t.Fatalf("the admitted provider's check-in: %d %v", code, body)
	}
	admittedElapsed := time.Since(started)
	wg.Wait()
	if admittedElapsed > 2*time.Second {
		t.Fatalf("the admitted provider waited %s behind the strangers", admittedElapsed)
	}
	rows, err := f.store.query(context.Background(), `SELECT COUNT(*) FROM listings WHERE admission='pending'`)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	rows.Next()
	rows.Scan(&n)
	rows.Close()
	if n > 200 {
		t.Fatalf("the store kept %d never-admitted providers", n)
	}
	if _, err := f.store.GetListing(context.Background(), "prov-admitted"); err != nil {
		t.Fatal("an admitted provider lost its row in the storm")
	}
}

func TestStateOfEveryAdmissionAndSuspension(t *testing.T) {
	cases := []struct {
		admission ListingAdmission
		suspended bool
		state     ListingState
	}{
		{AdmissionPending, false, ListingPending},
		{AdmissionPending, true, ListingSuspended},
		{AdmissionAdmitted, false, ListingListed},
		{AdmissionAdmitted, true, ListingSuspended},
		{AdmissionStopped, false, ListingStopped},
		{AdmissionStopped, true, ListingStopped},
	}
	for _, c := range cases {
		if got := StateOf(c.admission, c.suspended); got != c.state {
			t.Fatalf("StateOf(%s, %v) = %s, want %s", c.admission, c.suspended, got, c.state)
		}
	}
}

// letIn admits a provider as an admin does who has just looked at it.
func letIn(t *testing.T, store *SQLiteStore, appID, owner string, at int64) {
	t.Helper()
	l, err := store.GetListing(context.Background(), appID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.AdmitListing(context.Background(), l, "0xadmin", owner, at); err != nil || !ok {
		t.Fatal(ok, err)
	}
}

func TestAdmissionSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "restart.db")
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(); err != nil {
		t.Fatal(err)
	}
	e1Upsert(t, s, "prov-1")
	ctx := context.Background()
	letIn(t, s, "prov-1", "0xowner", 100)
	for i := 0; i < 25; i++ {
		if err := s.InsertProviderDecision(ctx, Decision{AppID: "prov-1", At: int64(i), By: "0xadmin",
			Action: "note", Reason: "d", Owner: "0xowner"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if err := s2.Migrate(); err != nil {
		t.Fatal(err)
	}
	l, err := s2.GetListing(ctx, "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.Admission != AdmissionAdmitted || l.AdmissionOwner != "0xowner" || l.State != ListingListed {
		t.Fatalf("the admission did not survive the restart: %+v", l)
	}
	if l.FirstListedAt != 100 {
		t.Fatalf("first_listed_at %d, want 100 (the first moment it was listed)", l.FirstListedAt)
	}
	applied, err := s2.AdmitListing(ctx, l, "0xadmin", "0xowner", 200)
	if err != nil {
		t.Fatal(err)
	}
	if applied {
		t.Fatal("admitting an admitted provider must change nothing")
	}

	ds, err := s2.ProviderDecisions(ctx, "prov-1", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 20 {
		t.Fatalf("%d decisions kept, want 20", len(ds))
	}
	if ds[0].At != 24 {
		t.Fatalf("the newest decision is at %d, want 24", ds[0].At)
	}
}

func TestOwnerChangedForAdmittedPendingAndStopped(t *testing.T) {
	newOwner := common.HexToAddress("0x" + strings.Repeat("ee", 20))
	for _, tc := range []struct {
		admission ListingAdmission
	}{
		{AdmissionAdmitted}, {AdmissionPending}, {AdmissionStopped},
	} {
		t.Run(string(tc.admission), func(t *testing.T) {
			f := newE2Fixture(t)
			f.wired(t, "prov-1", false)
			e3Insert(t, f, "prov-1", func(l *Listing) { l.Admission = tc.admission })
			f.owners.owners["prov-1"] = newOwner
			if err := f.br.RefreshListings(context.Background()); err != nil {
				t.Fatal(err)
			}
			l, err := f.store.GetListing(context.Background(), "prov-1")
			if err != nil {
				t.Fatal(err)
			}
			if l.Owner != strings.ToLower(newOwner.Hex()) {
				t.Fatalf("the new owner was not stored: %q", l.Owner)
			}
			switch tc.admission {
			case AdmissionAdmitted:
				if l.Admission != AdmissionPending || l.State != ListingPending {
					t.Fatalf("admission %s state %s, want pending after another owner", l.Admission, l.State)
				}
				if l.ShownNote() != noteOwnerChanged {
					t.Fatalf("note %q, want %q", l.ShownNote(), noteOwnerChanged)
				}
			case AdmissionPending:
				if l.State != ListingPending {
					t.Fatalf("state %s, want pending", l.State)
				}
			case AdmissionStopped:
				if l.State != ListingStopped || l.Admission != AdmissionStopped {
					t.Fatalf("a stopped provider must stay stopped: %s/%s", l.State, l.Admission)
				}
				if l.ShownNote() != "operator asked" {
					t.Fatalf("note %q, want the admin's reason", l.ShownNote())
				}
			}
		})
	}
}

func TestRefreshChecksAdmittedDespiteHangingStrangers(t *testing.T) {
	f := newE2Fixture(t)
	info := newE3Info()
	f.br.InfoClient = info
	ctx := context.Background()
	for i := 0; i < 200; i++ {
		app := "quiet-" + fmt.Sprint(i)
		url := "https://" + app + ".example"
		f.res.signers[app] = common.HexToAddress("0x" + strings.Repeat("77", 20))
		f.owners.owners[app] = common.HexToAddress("0x" + strings.Repeat("77", 20))
		l := &Listing{AppID: app,
			URL:           url,
			Owner:         "0x" + strings.Repeat("77", 20),
			BrokerAppID:   "broker-1",
			Rate:          appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			RunningCode:   e2RunningGood(),
			Code:          "provider 0.6.0",
			CodeApproved:  true,
			CodeReadAt:    1,
			CreatedAt:     1,
			UpdatedAt:     1,
			LastCheckinAt: time.Now().Unix()}
		if err := f.store.UpsertListing(ctx, l); err != nil {
			t.Fatal(err)
		}
		info.hang[url] = make(chan struct{})
		defer func(ch chan struct{}) { close(ch) }(info.hang[url])
	}
	f.wired(t, "prov-live", false)
	e3Insert(t, f, "prov-live", func(l *Listing) { l.Admission = AdmissionAdmitted })
	info.infos["https://prov-live.example"] = goodInfo()
	info.calls["https://prov-live.example"] = &atomic.Int64{}
	orig := info.calls["https://prov-live.example"]
	done := make(chan struct{})
	go func() {
		for orig.Load() == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		close(done)
	}()
	pass := make(chan error, 1)
	go func() { pass <- f.br.RefreshListings(ctx) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the admitted provider's check waited on hanging strangers")
	}
	if err := <-pass; err != nil {
		t.Fatal(err)
	}
}

func TestRefreshDropsSilentStrangers(t *testing.T) {
	f := newE2Fixture(t)
	ctx := context.Background()
	week := time.Now().Add(-8 * 24 * time.Hour).Unix()
	fresh := time.Now().Unix()
	rows := []struct {
		app      string
		checkin  int64
		admitted bool
		orders   bool
	}{
		{"silent", week, false, false},
		{"silent-kept", week, false, true},
		{"silent-admitted", week, true, false},
		{"fresh", fresh, false, false},
	}
	for _, r := range rows {
		l := &Listing{AppID: r.app,
			URL:           "https://" + r.app + ".example",
			Owner:         "0xowner",
			BrokerAppID:   "broker-1",
			Rate:          goodInfo().Rate,
			CreatedAt:     1,
			UpdatedAt:     1,
			LastCheckinAt: r.checkin,
			RunningCode:   e2RunningGood(),
			Code:          "provider 0.6.0",
			CodeApproved:  true,
			CodeReadAt:    1}
		if err := f.store.UpsertListing(ctx, l); err != nil {
			t.Fatal(err)
		}
		if r.admitted {
			letIn(t, f.store, r.app, "0xowner", 1)
		}
		if r.orders {
			f.openOrderOn(r.app)
		}
	}
	if err := f.br.RefreshStrangers(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.GetListing(ctx, "silent"); err == nil {
		t.Fatal("the stranger silent for a week was not dropped")
	}
	for _, keep := range []string{"silent-kept", "silent-admitted", "fresh"} {
		if _, err := f.store.GetListing(ctx, keep); err != nil {
			t.Fatalf("%s was dropped", keep)
		}
	}
}

func TestACheckThatBeganEarlierDoesNotUndoAnAdmission(t *testing.T) {
	f := newAdminWorld(t)
	f.e4wired(t, "prov-1", false)
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	web := f.br.InfoClient.(*e3Info)
	hang := make(chan struct{})
	web.infos[l.URL], web.hang[l.URL] = goodInfo(), hang
	ended := make(chan struct{})
	go func() { f.br.checkNow(context.Background(), "prov-1", ""); close(ended) }()
	waitFor(t, func() bool { return web.asked.Load() == 1 })

	next := common.HexToAddress("0x" + strings.Repeat("99", 20))
	f.owners.owners["prov-1"] = next
	if code, body := f.admit(t, "prov-1", next); code != http.StatusOK {
		t.Fatalf("%d %v", code, body)
	}
	close(hang)
	<-ended
	if l, _ = f.store.GetListing(context.Background(), "prov-1"); l.State != ListingListed || l.Owner != strings.ToLower(next.Hex()) {
		t.Fatalf("%s for %s, %q", l.State, l.Owner, l.ShownNote())
	}
}

func TestAnAdmissionLooksAtTheCodeWhenTheLastLookIsOld(t *testing.T) {
	for _, tc := range []struct {
		name, note string
		code       func(c *e2Code)
		status     int
	}{
		{"it still runs approved code", "", func(*e2Code) {}, http.StatusOK},
		{"it runs other code now", "node-1: ", func(c *e2Code) { c.running = e3WrongRunning() }, http.StatusConflict},
		{"the scan does not answer", noteCodeUnreadable, func(c *e2Code) { c.err = errors.New("down") }, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdminWorld(t)
			f.e4wired(t, "prov-1", false)
			l, _ := f.store.GetListing(context.Background(), "prov-1")
			f.br.InfoClient.(*e3Info).infos[l.URL] = goodInfo()
			f.br.checkNow(context.Background(), "prov-1", "")
			if _, err := f.store.exec(context.Background(), `UPDATE listings SET code_read_at=code_read_at-600`); err != nil {
				t.Fatal(err)
			}
			tc.code(f.code)
			code, body := f.admit(t, "prov-1", f.owners.owners["prov-1"])
			if code != tc.status {
				t.Fatalf("%d %v", code, body)
			}
			l, _ = f.store.GetListing(context.Background(), "prov-1")
			if tc.status == http.StatusOK {
				if l.State != ListingListed || f.br.codeReadLongAgo(l) {
					t.Fatalf("%s, its code was read at %d", l.State, l.CodeReadAt)
				}
				return
			}
			if note, _ := body["note"].(string); body["error"] != "code_not_approved" || !strings.HasPrefix(note, tc.note) || l.Admission != AdmissionPending {
				t.Fatalf("%v, admission %s", body, l.Admission)
			}
		})
	}
}

func (f *e4Fixture) admitLater(t *testing.T) chan adminAnswer {
	answer := make(chan adminAnswer, 1)
	go func() {
		code, body := f.admit(t, "prov-1", f.owners.owners["prov-1"])
		answer <- adminAnswer{code, body}
	}()
	return answer
}

func TestAStopHoldsAgainstAnAdmissionAskedForBefore(t *testing.T) {
	f := newAdminWorld(t)
	looks, goOn := heldLook(t, f)
	admitted := f.admitLater(t)
	<-looks
	if rec := f.adminReq(t, f.adminKey, http.MethodPost, "/v1/admin/providers/prov-1/stop", []byte(`{"reason":"do not use it"}`)); rec.Code != http.StatusOK {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body)
	}
	close(goOn)
	if a := <-admitted; a.code != http.StatusConflict || a.body["error"] != "decided_meanwhile" {
		t.Errorf("the admission: %d %v", a.code, a.body)
	}
	if l, _ := f.store.GetListing(context.Background(), "prov-1"); l.State != ListingStopped || l.AdmissionReason != "do not use it" {
		t.Fatalf("it is %s, reason %q", l.State, l.AdmissionReason)
	}
}

func TestAnAdmissionWaitsForACheckThatIsUnderWay(t *testing.T) {
	f := newAdminWorld(t)
	looks, goOn := heldLook(t, f)
	go f.br.checkNow(context.Background(), "prov-1", "")
	<-looks
	admitted := f.admitLater(t)
	select {
	case a := <-admitted:
		t.Errorf("before the check has ended: %d %v", a.code, a.body)
	case <-time.After(200 * time.Millisecond):
	}
	close(goOn)
	if a := <-admitted; a.code != http.StatusOK || a.body["state"] != "listed" {
		t.Fatalf("%d %v", a.code, a.body)
	}
}

func TestAutoAdmissionTakesANewOwnerToo(t *testing.T) {
	w := newCheckWorld(t)
	w.br.AutoAdmit = true
	w.provider(t, "prov-1", AdmissionPending)
	for _, digits := range []string{"77", "99"} {
		owner := common.HexToAddress("0x" + strings.Repeat(digits, 20))
		w.owners.owners["prov-1"] = owner
		w.now.Add(600)
		w.br.checkNow(context.Background(), "prov-1", "")
		if l := w.row(t, "prov-1"); l.State != ListingListed || l.AdmissionOwner != strings.ToLower(owner.Hex()) || l.AdmissionBy != "auto" {
			t.Fatalf("%s for %s by %s", l.State, l.AdmissionOwner, l.AdmissionBy)
		}
	}
}

func TestStrangersAtTheSameTimeStayWithinTheLimit(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "admitted", AdmissionAdmitted)
	var all sync.WaitGroup
	for i := range 60 {
		all.Go(func() {
			l := &Listing{AppID: fmt.Sprintf("app-%02d", i),
				State:     ListingPending,
				Admission: AdmissionPending,
				CreatedAt: int64(i)}
			if err := w.store.AddStranger(context.Background(), l, 20); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	listings, err := w.store.ListBriefListings(context.Background())
	if err != nil || len(listings) != 21 {
		t.Fatalf("%d providers are kept, %v, want the admitted one and 20 strangers", len(listings), err)
	}
}

func TestAnAdmissionForTheOwnerOfTodayIsStored(t *testing.T) {
	f := newAdminWorld(t)
	f.e4wired(t, "prov-1", true)
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	f.br.InfoClient.(*e3Info).infos[l.URL] = goodInfo()
	next := common.HexToAddress("0x" + strings.Repeat("99", 20))
	f.owners.owners["prov-1"] = next
	if code, body := f.admit(t, "prov-1", next); code != http.StatusOK || body["owner"] != strings.ToLower(next.Hex()) {
		t.Fatalf("%d %v", code, body)
	}
	f.br.checkNow(context.Background(), "prov-1", "")
	if l, _ = f.store.GetListing(context.Background(), "prov-1"); l.State != ListingListed || l.AdmissionOwner != strings.ToLower(next.Hex()) {
		t.Fatalf("%s, admitted for %s", l.State, l.AdmissionOwner)
	}
	decisions, err := f.store.ProviderDecisions(context.Background(), "prov-1", 5)
	if err != nil || len(decisions) != 2 {
		t.Fatalf("%d decisions, %v", len(decisions), err)
	}
}

func TestAnAdmissionAfterAFailedCheckWaitsForAGoodOne(t *testing.T) {
	f := newAdminWorld(t)
	f.e4wired(t, "prov-1", false)
	f.br.checkNow(context.Background(), "prov-1", "")
	code, body := f.admit(t, "prov-1", f.owners.owners["prov-1"])
	if code != http.StatusOK || body["state"] != "suspended" || body["note"] != noteUnreachable {
		t.Fatalf("%d %v", code, body)
	}
	f.br.checkNow(context.Background(), "prov-1", "")
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	if l.State != ListingSuspended {
		t.Fatalf("after another failed check: %s", l.State)
	}
	f.br.InfoClient.(*e3Info).infos[l.URL] = goodInfo()
	if err := f.br.RefreshFailingListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	if l, _ = f.store.GetListing(context.Background(), "prov-1"); l.State != ListingListed || l.FirstListedAt == 0 {
		t.Fatalf("after a good check: %s, first listed at %d", l.State, l.FirstListedAt)
	}
}

func TestAutoAdmissionDoesNotOverruleAStopOfTheSameMoment(t *testing.T) {
	f := newAdminWorld(t)
	f.br.AutoAdmit = true
	f.e4wired(t, "prov-1", false)
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	f.br.InfoClient.(*e3Info).infos[l.URL] = goodInfo()
	f.br.Store = &stopAfterCheck{Store: f.store, stop: func() {
		if ok, err := f.store.StopListing(context.Background(), "prov-1", "0xadmin", "no", 5); err != nil || !ok {
			t.Error(ok, err)
		}
	}}
	f.br.checkNow(context.Background(), "prov-1", "")
	if l, _ = f.store.GetListing(context.Background(), "prov-1"); l.State != ListingStopped {
		t.Fatalf("it is %s by %s", l.State, l.AdmissionBy)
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
