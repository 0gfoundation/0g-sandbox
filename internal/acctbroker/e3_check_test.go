package acctbroker

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/ethereum/go-ethereum/common"
)

type e3Info struct {
	mu    sync.Mutex
	infos map[string]*ProviderInfo
	snaps map[string][]SnapshotSize
	hang  map[string]chan struct{}
	calls map[string]*atomic.Int64
}

func newE3Info() *e3Info {
	return &e3Info{infos: map[string]*ProviderInfo{}, snaps: map[string][]SnapshotSize{},
		hang: map[string]chan struct{}{}, calls: map[string]*atomic.Int64{}}
}

func (f *e3Info) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	if c, ok := f.calls[url]; ok {
		c.Add(1)
	}
	if ch, ok := f.hang[url]; ok {
		<-ch
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.infos[url]
	if !ok {
		return nil, fmt.Errorf("no info for %s", url)
	}
	return info, nil
}

func (f *e3Info) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snaps[url], nil
}

type e3Alerter struct {
	mu     sync.Mutex
	kinds  []string
	detail []map[string]any
}

func (a *e3Alerter) Notify(ctx context.Context, kind alert.Kind, sev alert.Severity, message string, details map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.kinds = append(a.kinds, string(kind))
	a.detail = append(a.detail, details)
}

func e3Insert(t *testing.T, f *e2Fixture, app string, mut ...func(*Listing)) Listing {
	t.Helper()
	url := "https://" + app + ".example"
	owner := strings.ToLower(f.owners.owners[app].Hex())
	l := &Listing{AppID: app, URL: url, Owner: owner, BrokerAppID: "broker-1",
		Rate:          appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
		FirstListedAt: 1, CreatedAt: 1, UpdatedAt: 1, AdmissionOwner: owner,
		RunningCode: e2RunningGood(), Code: "provider 0.6.0", CodeApproved: true, CodeReadAt: 1}
	for _, m := range mut {
		m(l)
	}
	want := l.Admission
	if want == "" {
		want = AdmissionPending
	}
	l.Admission = AdmissionPending
	l.State = ListingPending
	if err := f.store.UpsertListing(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	switch want {
	case AdmissionAdmitted:
		if applied, err := f.store.AdmitListing(context.Background(), app, "0xadmin", owner, 1); err != nil || !applied {
			t.Fatal(applied, err)
		}
	case AdmissionStopped:
		if applied, err := f.store.AdmitListing(context.Background(), app, "0xadmin", owner, 1); err != nil || !applied {
			t.Fatal(applied, err)
		}
		if applied, err := f.store.StopListing(context.Background(), app, "0xadmin", "operator asked", 2); err != nil || !applied {
			t.Fatal(applied, err)
		}
	}
	got, err := f.store.GetListing(context.Background(), app)
	if err != nil {
		t.Fatal(err)
	}
	return *got
}

func e3WrongRunning() appcode.Running {
	return appcode.Running{Nodes: []appcode.Node{{
		Signer: "node-1",
		Starts: []appcode.Start{{
			At: 1, Result: "success", Proven: true, ComposeHash: strings.Repeat("c", 96),
			Images: map[string]string{"sandbox": "sha256:" + strings.Repeat("d", 64)},
		}},
	}}}
}

func TestRefreshSuspendsEachDefiniteFailureAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *e2Fixture)
		note  string
	}{
		{"unverified", func(t *testing.T, f *e2Fixture) {
			f.res.errs = map[string]error{"prov-1": fmt.Errorf("%w: gone", ErrAppNotVerified)}
		}, noteUnverified},
		{"code", func(t *testing.T, f *e2Fixture) {
			f.code.running = e3WrongRunning()
		}, noteCodeNotApproved},
		{"other-broker", func(t *testing.T, f *e2Fixture) {
			bad := goodInfo()
			bad.BrokerAppID = "broker-2"
			f.info.infos["https://prov-1.example"] = bad
		}, noteOtherBroker},
		{"price", func(t *testing.T, f *e2Fixture) {
			bad := goodInfo()
			bad.Rate.CPUKSecMicros = maxRateMicros + 1
			f.info.infos["https://prov-1.example"] = bad
		}, notePriceRange},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2Fixture(t)
			f.wired(t, "prov-1", false)
			e3Insert(t, f, "prov-1", func(l *Listing) { l.Admission = AdmissionAdmitted })
			tc.setup(t, f)
			if err := f.br.RefreshListings(context.Background()); err != nil {
				t.Fatal(err)
			}
			l, err := f.store.GetListing(context.Background(), "prov-1")
			if err != nil {
				t.Fatal(err)
			}
			if l.State != ListingSuspended || !l.Suspended {
				t.Fatalf("state %s suspended=%v, want suspended", l.State, l.Suspended)
			}
			if l.RefreshNote != tc.note {
				t.Fatalf("note %q, want %q", l.RefreshNote, tc.note)
			}
		})
	}
}

func TestRefreshPassingFailuresThreeStrikesThenRecovery(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(f *e2Fixture)
		fix  func(f *e2Fixture)
		note string
	}{
		{"identity", func(f *e2Fixture) { f.res.fail = true },
			func(f *e2Fixture) { f.res.fail = false }, noteIdentityFailed},
		{"owner", func(f *e2Fixture) { f.owners.errs["prov-1"] = fmt.Errorf("chain down") },
			func(f *e2Fixture) { delete(f.owners.errs, "prov-1") }, noteOwnerUnreadable},
		{"unreachable", func(f *e2Fixture) { f.info.fail = true },
			func(f *e2Fixture) { f.info.fail = false }, noteUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2Fixture(t)
			f.wired(t, "prov-1", false)
			e3Insert(t, f, "prov-1", func(l *Listing) { l.Admission = AdmissionAdmitted })
			ctx := context.Background()
			for i := 1; i <= 2; i++ {
				tc.fail(f)
				if err := f.br.RefreshListings(ctx); err != nil {
					t.Fatal(err)
				}
				l, _ := f.store.GetListing(ctx, "prov-1")
				if l.State != ListingListed {
					t.Fatalf("strike %d: state %s, want still listed", i, l.State)
				}
				if l.RefreshNote != tc.note {
					t.Fatalf("strike %d: note %q, want %q", i, l.RefreshNote, tc.note)
				}
			}
			tc.fail(f)
			if err := f.br.RefreshListings(ctx); err != nil {
				t.Fatal(err)
			}
			l, _ := f.store.GetListing(ctx, "prov-1")
			if l.State != ListingSuspended || !l.Suspended {
				t.Fatalf("the third strike must suspend: state %s suspended=%v", l.State, l.Suspended)
			}
			tc.fix(f)
			if err := f.br.RefreshListings(ctx); err != nil {
				t.Fatal(err)
			}
			l, _ = f.store.GetListing(ctx, "prov-1")
			if l.State != ListingListed {
				t.Fatalf("a good check must end the suspension: %s", l.State)
			}
		})
	}
}

func TestRefreshStoresTheCodeOfAListedProvider(t *testing.T) {
	f := newE2Fixture(t)
	f.wired(t, "prov-1", false)
	e3Insert(t, f, "prov-1", func(l *Listing) { l.Admission = AdmissionAdmitted; l.Code = "" })
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, err := f.store.GetListing(context.Background(), "prov-1")
	if err != nil {
		t.Fatal(err)
	}
	if l.Code != "provider 0.6.0" || !l.CodeApproved || len(l.RunningCode.Nodes) != 1 {
		t.Fatalf("code %q approved=%v nodes=%d", l.Code, l.CodeApproved, len(l.RunningCode.Nodes))
	}
}

func TestCodeReadingGraceAtNineAndElevenMinutes(t *testing.T) {
	for _, tc := range []struct {
		age  time.Duration
		good bool
	}{
		{9 * time.Minute, true}, {11 * time.Minute, false},
	} {
		t.Run(tc.age.String(), func(t *testing.T) {
			f := newE2Fixture(t)
			f.wired(t, "prov-1", false)
			now := time.Now()
			f.br.Now = func() time.Time { return now }
			e3Insert(t, f, "prov-1", func(l *Listing) {
				l.Admission = AdmissionAdmitted
				l.CodeReadAt = now.Add(-tc.age).Unix()
			})
			f.code.err = fmt.Errorf("scan down")
			if err := f.br.RefreshListings(context.Background()); err != nil {
				t.Fatal(err)
			}
			l, _ := f.store.GetListing(context.Background(), "prov-1")
			if tc.good {
				if l.State != ListingListed || l.RefreshNote != "" {
					t.Fatalf("the stored reading must count: state %s note %q", l.State, l.RefreshNote)
				}
			} else {
				if l.RefreshNote != noteCodeUnreadable {
					t.Fatalf("note %q, want %q", l.RefreshNote, noteCodeUnreadable)
				}
				if l.State != ListingListed {
					t.Fatalf("one passing failure must leave the state: %s", l.State)
				}
			}
		})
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
				if l.RefreshNote != noteOwnerChanged {
					t.Fatalf("note %q, want %q", l.RefreshNote, noteOwnerChanged)
				}
			case AdmissionPending:
				if l.State != ListingPending {
					t.Fatalf("state %s, want pending", l.State)
				}
			case AdmissionStopped:
				if l.State != ListingStopped || l.Admission != AdmissionStopped {
					t.Fatalf("a stopped provider must stay stopped: %s/%s", l.State, l.Admission)
				}
				if l.RefreshNote != "operator asked" {
					t.Fatalf("note %q, want the admin's reason", l.RefreshNote)
				}
			}
		})
	}
}

func TestStartupRejudgeAndCreateFindsNoProvider(t *testing.T) {
	f := newE2Fixture(t)
	f.wired(t, "prov-1", false)
	e3Insert(t, f, "prov-1", func(l *Listing) { l.Admission = AdmissionAdmitted })
	f.wired(t, "prov-2", false)
	e3Insert(t, f, "prov-2", func(l *Listing) {
		l.Admission = AdmissionAdmitted
		l.RunningCode = e3WrongRunning()
		l.CodeApproved = false
	})
	if _, err := f.store.ReplaceProviderSnapshots(context.Background(), "prov-1",
		[]SnapshotSize{{Name: "small", CPU: 1, MemGB: 1, DiskGB: 1}}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := f.br.RebuildTrust(ctx); err != nil {
		t.Fatal(err)
	}
	if err := f.br.RejudgeStoredCode(ctx); err != nil {
		t.Fatal(err)
	}
	l2, _ := f.store.GetListing(ctx, "prov-2")
	if l2.State != ListingSuspended || l2.RefreshNote != noteCodeNotApproved {
		t.Fatalf("prov-2 state %s note %q, want suspended/code not approved", l2.State, l2.RefreshNote)
	}
	l1, _ := f.store.GetListing(ctx, "prov-1")
	if l1.State != ListingListed {
		t.Fatalf("prov-1 state %s, want listed", l1.State)
	}
	snaps, err := f.store.AllProviderSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cands, _ := f.br.candidates(ctx, createRequest{Snapshot: "small"}, snaps)
	if len(cands) != 1 || cands[0].AppID != "prov-1" {
		t.Fatalf("candidates %v", cands)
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
		l := &Listing{AppID: app, URL: url, Owner: "0x" + strings.Repeat("77", 20), BrokerAppID: "broker-1",
			Rate:        appauth.Rate{CPUKSecMicros: 100, MemGBKSecMicros: 100, DiskGBKMinMicros: 100},
			RunningCode: e2RunningGood(), Code: "provider 0.6.0", CodeApproved: true, CodeReadAt: 1,
			CreatedAt: 1, UpdatedAt: 1, LastCheckinAt: time.Now().Unix()}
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
	select {
	case err := <-pass:
		t.Fatal("the pass finished before the strangers hung", err)
	default:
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
		l := &Listing{AppID: r.app, URL: "https://" + r.app + ".example", Owner: "0xowner",
			BrokerAppID: "broker-1", Rate: goodInfo().Rate, CreatedAt: 1, UpdatedAt: 1,
			LastCheckinAt: r.checkin, RunningCode: e2RunningGood(), Code: "provider 0.6.0",
			CodeApproved: true, CodeReadAt: 1}
		if r.admitted {
			l.Admission = AdmissionAdmitted
			l.AdmissionOwner = "0xowner"
		}
		if err := f.store.UpsertListing(ctx, l); err != nil {
			t.Fatal(err)
		}
		if r.admitted {
			if _, err := f.store.AdmitListing(ctx, r.app, "0xadmin", "0xowner", 1); err != nil {
				t.Fatal(err)
			}
		}
		if r.orders {
			f.openOrderOn(r.app)
		}
	}
	if err := f.br.RefreshListings(ctx); err != nil {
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

func TestCheckInFlightAnswersFromStore(t *testing.T) {
	f := newE2Fixture(t)
	info := newE3Info()
	f.br.InfoClient = info
	f.wired(t, "prov-1", false)
	e3Insert(t, f, "prov-1", func(l *Listing) { l.Admission = AdmissionAdmitted })
	url := "https://prov-1.example"
	info.infos[url] = goodInfo()
	release := make(chan struct{})
	info.hang[url] = release
	calls := &atomic.Int64{}
	info.calls[url] = calls
	go f.post(t, "prov-1", url)
	for calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	answered := make(chan int, 1)
	go func() {
		code, _ := f.post(t, "prov-1", url)
		answered <- code
	}()
	select {
	case code := <-answered:
		if code != http.StatusOK {
			t.Fatalf("second check-in answered %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the second check-in waited for the first check instead of the store")
	}
	close(release)
}

func TestCheckAlertsWaitsAndOtherApps(t *testing.T) {
	f := newE2Fixture(t)
	al := &e3Alerter{}
	f.br.SetAlerter(al)
	f.wired(t, "prov-wait", false)
	if _, body := f.post(t, "prov-wait", "https://prov-wait.example"); body["state"] != string(ListingPending) {
		t.Fatalf("answer %v", body)
	}
	if len(al.kinds) != 1 || al.kinds[0] != "provider_waits" {
		t.Fatalf("alerts %v, want one provider_waits", al.kinds)
	}
	f.post(t, "prov-wait", "https://prov-wait.example")
	if len(al.kinds) != 1 {
		t.Fatalf("a provider already waiting must not alert again: %v", al.kinds)
	}

	f.wired(t, "prov-other", false)
	e3Insert(t, f, "prov-other", func(l *Listing) { l.Admission = AdmissionAdmitted })
	f.code.per = map[string]appcode.Running{"prov-other": {Nodes: []appcode.Node{{
		Signer: "node-1", Others: []string{"side-app"},
		Starts: []appcode.Start{{
			At: 2, Result: "success", Proven: true, ComposeHash: e2ComposeHash,
			Images: map[string]string{"sandbox": "sha256:" + strings.Repeat("b", 64)},
		}},
	}}}}
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	kinds := al.kindsSoFar()
	found := 0
	for _, k := range kinds {
		if k == "provider_other_app" {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("provider_other_app alerts %d (%v), want 1", found, kinds)
	}
}

func (a *e3Alerter) kindsSoFar() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]string, len(a.kinds))
	copy(out, a.kinds)
	return out
}
