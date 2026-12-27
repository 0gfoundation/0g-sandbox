package acctbroker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"encoding/json"
	"github.com/0gfoundation/0g-sandbox/internal/appauth"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
)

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
	cands, _, _ := f.br.candidates(ctx, createRequest{Snapshot: "small"}, snaps)
	if len(cands) != 1 || cands[0].AppID != "prov-1" {
		t.Fatalf("candidates %v", cands)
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

func TestTheNextCheckSeesANewOwner(t *testing.T) {
	w := newCheckWorld(t)
	w.br.ownerCacheTTL = NewBroker(nil, "", nil, nil, nil, nil, nil).ownerCacheTTL
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.owners.owners["prov-1"] = common.HexToAddress("0x" + strings.Repeat("99", 20))
	w.now.Add(int64(checkEvery/time.Second) - 1)
	w.pass(t)
	if l := w.row(t, "prov-1"); l.State != ListingPending {
		t.Fatalf("it is %s for %s", l.State, l.Owner)
	}
}

func TestAReadingThatIsTooLongIsNotApprovedAndNotKept(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.br.CodeReader = codeReaderFunc(func() (appcode.Running, error) { return appcode.Running{}, appcode.ErrTooMuch })
	w.br.checkNow(context.Background(), "prov-1", "")
	l := w.row(t, "prov-1")
	if l.State != ListingSuspended || l.CodeApproved || l.CodeReadAt != w.now.Load() || l.CodeNote != appcode.ErrTooMuch.Error() || len(l.RunningCode.Nodes) != 0 {
		t.Fatalf("%s, approved %v, read at %d, %q, %d nodes", l.State, l.CodeApproved, l.CodeReadAt, l.CodeNote, len(l.RunningCode.Nodes))
	}
}

func (f *e3Info) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	if c, ok := f.calls[url]; ok {
		c.Add(1)
	}
	f.asked.Add(1)
	if ch, ok := f.hang[url]; ok {
		<-ch
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.infos[url]
	if !ok || info == nil {
		return nil, fmt.Errorf("no info for %s", url)
	}
	return info, nil
}

func (h *ar8HangInfo) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	if h.hangs[url] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.inner.FetchInfo(ctx, url, pins)
}

func TestAProvidersAddressLeavesNothingBehind(t *testing.T) {
	var open atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{}`)) }))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed:
			open.Add(-1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	client := &HTTPInfoClient{Pinned: true, dialOverride: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}}
	var asked sync.WaitGroup
	for i := range 40 {
		asked.Add(1)
		go func() {
			defer asked.Done()
			if _, err := client.FetchInfo(context.Background(), fmt.Sprintf("https://p%d.example", i), []string{pinOf(t, srv.Certificate())}); err != nil {
				t.Error(err)
			}
		}()
	}
	asked.Wait()
	waitFor(t, func() bool { return open.Load() == 0 })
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

func TestAProviderThatHasMovedIsFoundWhateverElseIsWrong(t *testing.T) {
	const next = "https://prov-1.example:8443"
	for name, wrong := range map[string]func(w *checkWorld){
		"its code is not approved":    func(w *checkWorld) { w.code.running = e3WrongRunning() },
		"its code cannot be read":     func(w *checkWorld) { w.code.err = errors.New("down"); w.now.Add(700) },
		"its owner cannot be read":    func(w *checkWorld) { w.owners.errs["prov-1"] = errors.New("down"); w.now.Add(1) },
		"it works for another broker": func(w *checkWorld) { w.web.infos[next].BrokerAppID = "broker-2" },
	} {
		for _, there := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, answers %v", name, there), func(t *testing.T) {
				w := newCheckWorld(t)
				w.provider(t, "prov-1", AdmissionAdmitted)
				w.web.infos[next] = goodInfo()
				wrong(w)
				want := next
				if !there {
					delete(w.web.infos, next)
					want = "https://prov-1.example"
				}
				w.br.checkNow(context.Background(), "prov-1", next)
				if l := w.row(t, "prov-1"); l.URL != want || l.RefreshNote == "" {
					t.Fatalf("its address is %s, note %q", l.URL, l.RefreshNote)
				}
			})
		}
	}
}

func TestAMachineWithAnotherTLSKeyIsFoundInTheSameCheck(t *testing.T) {
	const home, next = "https://prov-1.example", "https://prov-1.example:8443"
	for _, tc := range []struct {
		name, url string
		running   appcode.Running
		state     ListingState
	}{
		{"it has moved", next, e2RunningGood(), ListingListed},
		{"it has moved and runs other code", next, e3WrongRunning(), ListingSuspended},
		{"it is another machine at the same address", home, e2RunningGood(), ListingListed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCheckWorld(t)
			res := &changingResolver{w: w}
			res.pins.Store(&[]string{"old-key"})
			w.br.Resolver, w.br.resolverLease, w.br.resolverCache = res, 10*time.Minute, nil
			info := &keyedInfo{w.web, map[string]string{home: "old-key"}}
			w.br.InfoClient = info
			w.provider(t, "prov-1", AdmissionAdmitted)
			w.br.checkNow(context.Background(), "prov-1", "")
			if l := w.row(t, "prov-1"); l.State != ListingListed || l.RefreshNote != "" {
				t.Fatalf("before the move: %s %q", l.State, l.RefreshNote)
			}
			res.pins.Store(&[]string{"new-key"})
			info.keys[tc.url], w.web.infos[tc.url], w.code.running = "new-key", goodInfo(), tc.running
			w.now.Add(60)
			w.br.checkNow(context.Background(), "prov-1", tc.url)
			if l := w.row(t, "prov-1"); l.URL != tc.url || l.State != tc.state {
				t.Fatalf("it is %s at %s, %q", l.State, l.URL, l.RefreshNote)
			}
		})
	}
}

func TestASlowScanDoesNotHideAMove(t *testing.T) {
	const next = "https://prov-1.example:8443"
	setLimit(t, &checkTotalLimit, 200*time.Millisecond)
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.web.infos[next] = goodInfo()
	res := &changingResolver{w: w}
	res.pins.Store(&[]string{"key"})
	w.br.Resolver, w.br.InfoClient = res, &keyedInfo{w.web, map[string]string{next: "key"}}
	w.br.CodeReader = endlessCode{}
	w.now.Add(700)
	w.br.checkNow(context.Background(), "prov-1", next)
	if l := w.row(t, "prov-1"); l.URL != next || l.RefreshNote != noteCodeUnreadable {
		t.Fatalf("its address is %s, note %q", l.URL, l.RefreshNote)
	}
}

func TestK1SuspensionSetThenCleared(t *testing.T) {
	f := newK1Fixture(t)
	stop := Verdict{Serve: false, Reason: "non_payment"}
	serve := Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: "acc-1"}}}
	f.setVerdict("key-1", stop)
	f.setVerdict("key-2", stop)
	f.acct.push(AccountEvent{AccountID: "acc-1", Type: "suspension", Reason: "non_payment"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-120, "key-1", "key-2"); a["sbx-key-1"].Verdict != "stop" || a["sbx-key-2"].Verdict != "stop" {
		t.Fatalf("suspension not applied: %+v", a)
	}
	f.setVerdict("key-1", serve)
	f.setVerdict("key-2", serve)
	f.acct.push(AccountEvent{AccountID: "acc-1", Type: "suspension", Reason: "cleared"})
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a := f.report(t, 1800000000-60, "key-1", "key-2"); a["sbx-key-1"].Verdict != "continue" || a["sbx-key-2"].Verdict != "continue" {
		t.Fatalf("cleared suspension not applied: %+v", a)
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

func newB4Fixture(t *testing.T, apps ...string) *b4Fixture {
	t.Helper()
	if len(apps) == 0 {
		apps = []string{"prov-a", "prov-b", "prov-c"}
	}
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	ownKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	owner := crypto.PubkeyToAddress(ownKey.PublicKey)
	owners := map[string]common.Address{}
	srvs := map[string]*b4ServerBehavior{}
	urls := map[string]string{}
	for _, app := range apps {
		owners[app] = owner
		s := newB4Server()
		srvs[app] = s
		ts := httptest.NewServer(s.handler())
		t.Cleanup(ts.Close)
		urls[app] = ts.URL
	}
	reg := &fakeRegistry{owners: owners}
	res := &fakeResolver{signers: map[string]common.Address{}, lease: 10 * time.Minute}
	for _, app := range apps {
		res.signers[app] = common.HexToAddress("0x1")
	}
	br := &Broker{Store: store,
		AppID:       "broker-1",
		Resolver:    res,
		MaxItemAge:  3600,
		InfoClient:  &HTTPInfoClient{Client: &http.Client{Timeout: 5 * time.Second}},
		OwnerReader: reg,
		Now:         func() time.Time { return time.Now() }}
	br.Approved = e2ApprovedList(t)
	br.CodeReader = &e2Code{running: e2RunningGood()}
	br.ownerCacheTTL = 0
	for _, app := range apps {
		l := &Listing{AppID: app,
			URL:           urls[app],
			Owner:         strings.ToLower(owner.Hex()),
			State:         ListingPending,
			Rate:          appauth.Rate{CPUKSecMicros: 1, MemGBKSecMicros: 1, DiskGBKMinMicros: 1},
			BrokerAppID:   "broker-1",
			FirstListedAt: 1,
			CreatedAt:     1,
			UpdatedAt:     1}
		if err := store.UpsertListing(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		letIn(t, store, app, strings.ToLower(owner.Hex()), 1)
	}
	return &b4Fixture{t: t, store: store, br: br, apps: apps, srvs: srvs, urls: urls, reg: reg, res: res, ownKey: ownKey}
}

func TestAnAppTappNoLongerFindsIsSuspendedAtOnce(t *testing.T) {
	f := newB4Fixture(t, "prov-a")
	f.br.Resolver = errResolver{fmt.Errorf("lookup: %w", ErrAppNotVerified)}
	f.refresh()
	if l := f.listing("prov-a"); l.State != ListingSuspended || l.RefreshNote != "app no longer verified" {
		t.Fatalf("after one definite answer: %s, %q", l.State, l.RefreshNote)
	}
}

func TestAFailedPriceLookupAfterAMismatchIsNoFailedRefresh(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	f.br.InfoClient = &fakeInfo{fail: true}
	f.prov1.failMode = "rate_mismatch"
	f.prov1.failN.Store(4)
	for i := 0; i < 4; i++ {
		if code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) { b["provider_app_id"] = "prov-1" }), nil); code != http.StatusConflict {
			t.Fatalf("create %d: %d %s", i+1, code, body)
		}
	}
	if l, err := f.store.GetListing(context.Background(), "prov-1"); err != nil || l.State != ListingListed {
		t.Fatalf("four creates of one minute took the provider off the market: %s, %v", l.State, err)
	}
}

func TestR5DeadlineCutReadIsNotABackedOffFailure(t *testing.T) {
	store := n2Open(t, filepath.Join(t.TempDir(), "db"))
	clock := &clockBox{t: time.Unix(1800000600, 0)}
	c := &n4Client{n2Client: n2Client{lookups: map[string]int{}, fail: map[string]bool{}, suspended: map[string]bool{}},
		hang: map[string]bool{"0xa": true}, hangWait: time.Minute}
	n2Seed(t, store, "ord-a", "sbx-a", "acc-a", "pr-a", "key-a", "0xa")
	br := n2Broker(store, c, clock)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := br.RefreshOpenOrderTriples(ctx); err != nil {
		t.Fatal(err)
	}
	if !n4Seen(t, c, "0xa") {
		t.Fatal("the pass did not look the key up")
	}
	if !br.refreshBackoff.due("key-a", false, clock.Now().Add(30*time.Second)) {
		t.Fatal("a read cut off by the pass deadline was backed off")
	}
}

func TestR7bOneProvidersFailingListSuspendsOnlyIt(t *testing.T) {
	f := newR7bListingsFixture(t)
	f.srvA.rate.Store(111)
	f.srvC.rate.Store(333)
	rates := r7bRefreshedRates(t, f)
	if rates["prov-a"] != 111 || rates["prov-c"] != 333 {
		t.Fatalf("the first pass did not refresh the neighbours: %v", rates)
	}
	if !f.br.trustsApp("prov-b") {
		t.Fatal("the healthy listing was not trusted after the first pass")
	}
	f.srvB.failList.Store(true)
	f.srvA.rate.Store(222)
	rates = r7bRefreshedRates(t, f)
	if rates["prov-a"] != 222 {
		t.Fatalf("a failing snapshot list froze the pass for its neighbours: %v", rates)
	}
	if rates["prov-b_state"] != 0 {
		t.Fatalf("one failing list suspended the listing before three failures in a row: %v", rates)
	}
	if !f.br.trustsApp("prov-b") {
		t.Fatal("a listing kept listed after one failure is no longer trusted")
	}
	r7bRefreshedRates(t, f)
	rates = r7bRefreshedRates(t, f)
	if rates["prov-b_state"] != 1 {
		t.Fatalf("the failing listing was not suspended on the third failure: %v", rates)
	}
	if f.br.trustsApp("prov-b") {
		t.Fatal("a suspended listing is still trusted")
	}
	f.srvB.failList.Store(false)
	f.srvA.rate.Store(555)
	rates = r7bRefreshedRates(t, f)
	if rates["prov-a"] != 555 {
		t.Fatalf("a recovered neighbour was not refreshed: %v", rates)
	}
	if rates["prov-b_state"] != 0 {
		t.Fatalf("the failing listing did not return with the first success: %v", rates)
	}
	if !f.br.trustsApp("prov-b") {
		t.Fatal("the recovered listing is not trusted again")
	}
}

func TestR7bRefreshNoteCountsDuplicatesAndTruncation(t *testing.T) {
	f := newR7bListingsFixture(t)
	entries := `[{"name":"dup","state":"active","cpu":2,"mem":4,"disk":10},{"name":"dup","state":"active","cpu":4,"mem":4,"disk":10}`
	for i := 0; i < 560; i++ {
		entries += fmt.Sprintf(`,{"name":"snap-%03d","state":"active","cpu":1,"mem":1,"disk":1}`, i)
	}
	entries += `]`
	f.srvB.snaps.Store(entries)
	if err := f.br.RefreshListings(context.Background()); err != nil {
		t.Fatal(err)
	}
	resp, err := f.br.ListPublicListings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Listings []struct {
			AppID     string `json:"app_id"`
			Snapshots []struct {
				Name string `json:"name"`
			} `json:"snapshots"`
		} `json:"listings"`
	}
	if err := json.Unmarshal(resp, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, l := range parsed.Listings {
		if l.AppID != "prov-b" {
			continue
		}
		if len(l.Snapshots) != 500 {
			t.Fatalf("prov-b shows %d snapshots, want the list capped at 500", len(l.Snapshots))
		}
		dups := 0
		for _, sn := range l.Snapshots {
			if sn.Name == "dup" {
				dups++
			}
		}
		if dups != 1 {
			t.Fatalf("the duplicate was kept %d times, want once", dups)
		}
		return
	}
	t.Fatal("prov-b is missing from the public listings")
}

func TestR7bEachRefreshPassLogsItsMetrics(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenSQLite(dir + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Migrate(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		keyID := fmt.Sprintf("key-met-%d", i)
		if err := store.CreateOrder(context.Background(), &Order{ID: fmt.Sprintf("ord-met-%d", i),
			ProviderAppID: "prov-1", SandboxID: fmt.Sprintf("sbx-met-%d", i),
			AccountID: "acc-met", PrincipalID: "pr-1", KeyID: keyID,
			CPU: 1, MemGB: 1, DiskGB: 1, State: OrderOpen,
			CreatedAt: 1700000000, UpdatedAt: 1700000000, OpenedAt: 1700000000}); err != nil {
			t.Fatal(err)
		}
		if err := store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-met",
			PrincipalID: "pr-1", KeyID: keyID, Serve: true, RefreshedAt: 1700000000}); err != nil {
			t.Fatal(err)
		}
	}
	core, logs := observer.New(zap.InfoLevel)
	undo := zap.ReplaceGlobals(zap.New(core))
	defer undo()
	br := &Broker{Store: store,
		AppID:    "broker-1",
		Accounts: &r7bVerdictAccount{},
		Now:      func() time.Time { return time.Unix(1700000900, 0) }}
	if err := br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	metricLine := ""
	wanted := map[string]bool{"due": false, "read": false, "failed": false, "oldest_age_secs": false}
	for _, e := range logs.All() {
		got := map[string]bool{}
		for _, f := range e.Context {
			got[f.Key] = true
		}
		all := true
		for k := range wanted {
			if !got[k] {
				all = false
			}
		}
		if all {
			metricLine = e.Message
			for k := range wanted {
				wanted[k] = got[k]
			}
		}
	}
	if metricLine == "" {
		t.Fatalf("no pass logged a metric line with due, read, failed and oldest age: %d entries", logs.Len())
	}
}
