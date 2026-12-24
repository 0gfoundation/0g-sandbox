package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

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

type silentGateway struct {
	mu     sync.Mutex
	bodies []string
}

func (g *silentGateway) Forward(_ context.Context, _ *Listing, _, _ string, body, _ []byte) (int, []byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bodies = append(g.bodies, string(body))
	return 0, nil, errors.New("no answer")
}

func TestAnUnansweredCreateIsRepeatedOnlyToAProviderThatIsStillTrusted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		then  func(t *testing.T, f *userFixture)
		again int
	}{
		{"nothing has changed", func(*testing.T, *userFixture) {}, 1},
		{"its code is not approved any more", func(t *testing.T, f *userFixture) {
			f.br.CodeReader = &e2Code{running: e3WrongRunning()}
			if err := f.br.RefreshListings(context.Background()); err != nil {
				t.Fatal(err)
			}
		}, 0},
		{"an admin has stopped it", func(t *testing.T, f *userFixture) {
			if ok, err := f.store.StopListing(context.Background(), "prov-1", "0xadmin", "not trusted", 5); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUserFixture(t)
			f.addListings()
			gw := &silentGateway{}
			f.br.ProviderGateway = gw
			if code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, func(b map[string]any) {
				b["provider_app_id"], b["env"] = "prov-1", map[string]string{"API_TOKEN": "customer-secret"}
			}), nil); code != http.StatusGatewayTimeout {
				t.Fatalf("create: %d %s", code, body)
			}
			tc.then(t, f)
			gw.bodies = nil
			later := f.br.Now().Add(200 * time.Second)
			f.br.Now = func() time.Time { return later }
			if err := f.br.ReapPlacingOrders(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(gw.bodies) != tc.again {
				t.Fatalf("the customer's env went out %d times more, want %d", len(gw.bodies), tc.again)
			}
		})
	}
}

func TestTheLastMinutesOfAnOrderAreTakenInEveryState(t *testing.T) {
	ctx := context.Background()
	write := func(change func(w *CheckWrite)) func(*testing.T, *SQLiteStore) {
		return func(t *testing.T, store *SQLiteStore) {
			l, err := store.GetListing(ctx, "prov-1")
			if err != nil {
				t.Fatal(err)
			}
			w := storedAs(*l)
			change(&w)
			w.State = StateOf(w.Admission, w.Suspended)
			if ok, err := store.WriteCheck(ctx, "prov-1", l.Version, w); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
	}
	for _, tc := range []struct {
		state ListingState
		into  func(*testing.T, *SQLiteStore)
	}{
		{ListingListed, func(*testing.T, *SQLiteStore) {}},
		{ListingSuspended, write(func(w *CheckWrite) { w.Suspended = true })},
		{ListingPending, write(func(w *CheckWrite) { w.Admission, w.Owner = AdmissionPending, "0xnext" })},
		{ListingStopped, func(t *testing.T, store *SQLiteStore) {
			if ok, err := store.StopListing(ctx, "prov-1", "0xadmin", "too slow", 1); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			f := newTrustFixture(t)
			l, err := f.store.GetListing(ctx, "prov-1")
			if err != nil {
				t.Fatal(err)
			}
			letIn(t, f.store, "prov-1", l.Owner, 1)
			tc.into(t, f.store)
			if l, _ = f.store.GetListing(ctx, "prov-1"); l.State != tc.state {
				t.Fatalf("it is %s", l.State)
			}
			first := time.Now().Unix()/60*60 - 180
			deleted := first + 90
			if _, _, err := f.store.CloseOrderWithDelete(ctx, "ord-1", "prov-1", "sbx-1", []byte(`{}`), deleted); err != nil {
				t.Fatal(err)
			}
			for i, closed := range []bool{false, true} {
				if code := f.postReport(first+60*int64(i), closed); code != http.StatusOK {
					t.Errorf("minute %d of an order that the customer has closed: %d", i+1, code)
				}
			}
			var charges int
			if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM account_outbox`).Scan(&charges); err != nil || charges != 2 {
				t.Errorf("%d charges, %v, want one for each of the two minutes", charges, err)
			}
		})
	}
}

func TestAShorterListAtTheStartTellsTheAdmin(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.br.Approved = &appcode.List{}
	for range 2 {
		if err := w.br.RejudgeStoredCode(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := w.alerts.count(alert.KindListingSuspended); n != 1 || w.row(t, "prov-1").State != ListingSuspended {
		t.Fatalf("%d alerts, want 1", n)
	}
}

func realAlerter(t *testing.T) (alert.Alerter, func(kind alert.Kind) []map[string]any) {
	got := make(chan map[string]any, 100)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		got <- m
	}))
	t.Cleanup(srv.Close)
	return alert.NewWebhook(srv.URL, "broker-1", nil, time.Hour, zap.NewNop()), func(kind alert.Kind) []map[string]any {
		all := []map[string]any{}
		for {
			select {
			case m := <-got:
				if m["kind"] == string(kind) {
					all = append(all, m)
				}
			case <-time.After(300 * time.Millisecond):
				return all
			}
		}
	}
}

func TestAnAlertIsNotHiddenBehindAnEarlierOne(t *testing.T) {
	w := newCheckWorld(t)
	alerter, told := realAlerter(t)
	w.br.Alerter = alerter
	w.provider(t, "prov-1", AdmissionAdmitted)
	check := func(running appcode.Running) {
		w.code.running = running
		w.now.Add(60)
		w.br.checkNow(context.Background(), "prov-1", "")
	}
	started := func(apps ...string) appcode.Running {
		r := e2RunningGood()
		r.Nodes[0].Others = apps
		return r
	}
	check(started("node-exporter"))
	check(started("node-exporter", "socket-reader"))
	if n := len(told(alert.KindProviderOtherApp)); n != 2 {
		t.Errorf("%d alerts for two other apps, one a minute after the other", n)
	}
	w.web.infos["https://prov-1.example"] = nil
	for range suspendAfterFails {
		check(e2RunningGood())
	}
	w.web.infos["https://prov-1.example"] = goodInfo()
	check(e2RunningGood())
	for range 3 {
		check(e3WrongRunning())
		check(e2RunningGood())
	}
	if n := len(told(alert.KindListingSuspended)); n != 4 {
		t.Errorf("%d alerts for four pauses within an hour", n)
	}
}

type movingInfo struct {
	*e3Info
	moved func(round int64)
	round atomic.Int64
}

func (m *movingInfo) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	if strings.Contains(url, "mover") {
		m.moved(m.round.Add(1))
		return goodInfo(), nil
	}
	return m.e3Info.FetchInfo(ctx, url, pins)
}

func TestAProviderThatMovesAllTheTimeHoldsUpNobody(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "mover", AdmissionAdmitted)
	w.br.InfoClient = &movingInfo{e3Info: w.web, moved: func(round int64) {
		if round < 200 {
			w.br.checkNow(context.Background(), "mover", fmt.Sprintf("https://mover-%d.example", round))
		}
	}}
	w.pass(t)
	if n := w.br.InfoClient.(*movingInfo).round.Load(); n != int64(addressesInARow) {
		t.Fatalf("one check asked it %d times", n)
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

type codeReaderFunc func() (appcode.Running, error)

func (f codeReaderFunc) RunningCode(context.Context, string) (appcode.Running, error) { return f() }

func TestCheckinsInARowAreCheckedOnce(t *testing.T) {
	f := newE2Fixture(t)
	var now atomic.Int64
	now.Store(time.Now().Unix())
	f.br.Now = func() time.Time { return time.Unix(now.Load(), 0) }
	f.br.checkinRest = 20 * time.Second
	f.wired(t, "prov-1", false)
	var readings atomic.Int64
	f.br.CodeReader = codeReaderFunc(func() (appcode.Running, error) {
		readings.Add(1)
		return e2RunningGood(), nil
	})
	asked := func(url string) int64 {
		t.Helper()
		before := readings.Load()
		if code, body := f.post(t, "prov-1", url); code != http.StatusOK || body["state"] != "pending" {
			t.Fatalf("%d %v", code, body)
		}
		return readings.Load() - before
	}
	if n := asked("https://prov-1.example"); n != 1 {
		t.Fatalf("the first check-in: %d readings", n)
	}
	now.Add(19)
	if n := asked("https://prov-1.example"); n != 0 {
		t.Errorf("19 s later: %d readings", n)
	}
	if n := asked("https://prov-1b.example"); n != 1 {
		t.Errorf("with another address: %d readings", n)
	}
	now.Add(20)
	if n := asked("https://prov-1.example"); n != 1 {
		t.Errorf("20 s after the last check: %d readings", n)
	}
}

func TestACheckinThatIsNotCheckedDoesNotReadALongReading(t *testing.T) {
	f := newE2Fixture(t)
	f.br.checkinRest = 20 * time.Second
	f.wired(t, "prov-1", false)
	if code, body := f.post(t, "prov-1", "https://prov-1.example"); code != http.StatusOK {
		t.Fatalf("%d %v", code, body)
	}
	if _, err := f.store.exec(context.Background(), `UPDATE listings SET running_code='not json'`); err != nil {
		t.Fatal(err)
	}
	if code, body := f.post(t, "prov-1", "https://prov-1.example"); code != http.StatusOK || body["state"] != "pending" {
		t.Fatalf("a second later: %d %v", code, body)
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

// heldLook makes the code of prov-1 due for another look, which then hangs until goOn is closed.
func heldLook(t *testing.T, f *e4Fixture) (looks, goOn chan struct{}) {
	t.Helper()
	f.e4wired(t, "prov-1", false)
	l, _ := f.store.GetListing(context.Background(), "prov-1")
	f.br.InfoClient.(*e3Info).infos[l.URL] = goodInfo()
	f.br.checkNow(context.Background(), "prov-1", "")
	if _, err := f.store.exec(context.Background(), `UPDATE listings SET code_read_at=code_read_at-600`); err != nil {
		t.Fatal(err)
	}
	looks, goOn = make(chan struct{}), make(chan struct{})
	f.br.CodeReader = codeReaderFunc(func() (appcode.Running, error) {
		close(looks)
		<-goOn
		return e2RunningGood(), nil
	})
	return looks, goOn
}

type adminAnswer struct {
	code int
	body map[string]any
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

type changingResolver struct {
	w    *checkWorld
	pins atomic.Pointer[[]string]
}

func (r *changingResolver) Resolve(context.Context, string) (common.Address, []string, time.Time, error) {
	return common.Address{}, *r.pins.Load(), r.w.br.Now().Add(time.Hour), nil
}

// keyedInfo answers only one who expects the key of the machine at that address.
type keyedInfo struct {
	*e3Info
	keys map[string]string
}

func (k *keyedInfo) FetchInfo(ctx context.Context, url string, pins []string) (*ProviderInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(pins) != 1 || pins[0] != k.keys[url] {
		return nil, errors.New("another key than the pinned one")
	}
	return k.e3Info.FetchInfo(ctx, url, pins)
}

func (k *keyedInfo) FetchSnapshots(ctx context.Context, url string, pins []string) ([]SnapshotSize, error) {
	if len(pins) != 1 || pins[0] != k.keys[url] {
		return nil, errors.New("another key than the pinned one")
	}
	return k.e3Info.FetchSnapshots(ctx, url, pins)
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

type endlessCode struct{}

func (endlessCode) RunningCode(ctx context.Context, _ string) (appcode.Running, error) {
	<-ctx.Done()
	return appcode.Running{}, ctx.Err()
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

func TestTheLastAddressAProviderGivesCounts(t *testing.T) {
	const home, away = "https://prov-1.example", "https://prov-1.example:8443"
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	w.web.infos[away] = goodInfo()
	hang, ended := make(chan struct{}), make(chan struct{})
	w.web.hang[away] = hang
	before := w.web.asked.Load()
	go func() { w.br.checkNow(context.Background(), "prov-1", away); close(ended) }()
	waitFor(t, func() bool { return w.web.asked.Load() > before })
	w.br.checkNow(context.Background(), "prov-1", home)
	close(hang)
	<-ended
	if l := w.row(t, "prov-1"); l.URL != home {
		t.Fatalf("its address is %s", l.URL)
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

type stopAfterCheck struct {
	Store
	stop func()
}

func (s *stopAfterCheck) WriteCheck(ctx context.Context, app string, version int64, w CheckWrite) (bool, error) {
	ok, err := s.Store.WriteCheck(ctx, app, version, w)
	s.stop()
	return ok, err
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

func TestALongReadingIsNotReadBeforeASignature(t *testing.T) {
	w := newCheckWorld(t)
	w.provider(t, "prov-1", AdmissionAdmitted)
	if _, err := w.store.exec(context.Background(), `UPDATE listings SET running_code='not json'`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.store.GetListing(context.Background(), "prov-1"); err == nil {
		t.Fatal("the reading is not read at all")
	}
	window := w.now.Load()/60*60 - 120
	if status, body := w.report(t, "prov-1", fmt.Sprintf(`{"window_start":%d,"window_end":%d,"items":[]}`, window, window+60)); status != http.StatusOK {
		t.Errorf("a usage report: %d %s", status, body)
	}
	for _, path := range []string{"/v1/checkin", "/v1/usage"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"url":"https://prov-1.example"}`))
		req.Header.Set("X-App-Id", "prov-1")
		rec := httptest.NewRecorder()
		w.br.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a signature: %d", path, rec.Code)
		}
	}
	if _, err := w.br.ListPublicListings(context.Background()); err != nil {
		t.Errorf("the price list: %v", err)
	}
	snaps, err := w.store.AllProviderSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if all, _, _ := w.br.candidates(context.Background(), createRequest{Snapshot: "node-24"}, snaps); len(all) != 1 {
		t.Errorf("%d providers for a create", len(all))
	}
}
