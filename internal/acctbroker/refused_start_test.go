package acctbroker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/alert"
)

// refusedStart has another user of the account start own. The provider refuses, after what happens meanwhile, and the
// sandbox has to be paid by whoever paid for it before.
func refusedStart(t *testing.T, f *userFixture, colleague *d11Caller, own *Order, meanwhile func(), answer func() (int, []byte, error)) {
	t.Helper()
	provider := f.br.ProviderGateway
	defer func() { f.br.ProviderGateway = provider }()
	f.br.ProviderGateway = forwardFunc(func(ctx context.Context, l *Listing, method, path string, body, payload []byte) (int, []byte, error) {
		if !strings.HasSuffix(path, "/start") {
			return provider.Forward(ctx, l, method, path, body, payload)
		}
		if started := orderOf(t, f, own.AccountID, own.SandboxID); started.KeyID == own.KeyID {
			t.Error("the start did not reach the books")
		}
		if meanwhile != nil {
			meanwhile()
		}
		if answer != nil {
			return answer()
		}
		return http.StatusServiceUnavailable, []byte(`{}`), nil
	})
	colleague.do(t, http.MethodPost, "/api/sandbox/"+own.SandboxID+"/start", nil)
	if now := orderOf(t, f, own.AccountID, own.SandboxID); now.KeyID != own.KeyID {
		t.Fatalf("%s pays after the refused start, before it was %s", now.KeyID, own.KeyID)
	}
}

// twoKeys are two registered keys of one account, the first one's sandbox, and the second one as the colleague.
func twoKeys(t *testing.T) (f *userFixture, w *walletUsers, c, colleague *d11Caller, wall *clockBox, own *Order) {
	t.Helper()
	f, w, c, wall = walletFixture(t)
	colleague = anotherWallet(t, f)
	registerKey(f, c.addr, "acc-w", "pr-one", "key-one")
	registerKey(f, colleague.addr, "acc-w", "pr-two", "key-two")
	own = c.mustCreate(t, "acc-w")
	wall.advance(time.Minute)
	return f, w, c, colleague, wall, own
}

func (f *userFixture) keyState(t *testing.T, id string) KeyState {
	t.Helper()
	state, _, err := f.store.StoredKeyState(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// cleans is the clean-up that the minute brings while a start is under way.
func (f *userFixture) cleans(t *testing.T) func() {
	return func() {
		if err := f.br.CleanOldRows(context.Background()); err != nil {
			t.Error(err)
		}
	}
}

// runsOn is for how many hours the sandbox is told to go on, a pass and a clean-up in each, up to four days.
func (f *userFixture) runsOn(t *testing.T, wall *clockBox, own *Order) int {
	t.Helper()
	for hour := range 96 {
		passes(t, f, wall, time.Hour, 1)
		f.cleans(t)()
		if d1UsageVerdict(t, f, own, wall.Now()) == "stop" {
			return hour
		}
	}
	return 96
}

type undoFails struct {
	*SQLiteStore
	times int
}

func (s *undoFails) UndoStart(ctx context.Context, before *Order, now int64) error {
	if s.times--; s.times >= 0 {
		return errors.New("database is locked")
	}
	return s.SQLiteStore.UndoStart(ctx, before, now)
}

func TestARefusedStartIsTakenBackThoughAStatementFails(t *testing.T) {
	f, _, _, colleague, _, own := twoKeys(t)
	f.br.Store = &undoFails{SQLiteStore: f.store, times: 2}
	refusedStart(t, f, colleague, own, nil, nil)
}

func TestARefusalCountsThoughItsWordsBreakOff(t *testing.T) {
	f, _, _, colleague, _, own := twoKeys(t)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		conn.Write([]byte("HTTP/1.1 409 Conflict\r\nContent-Type: application/json\r\nContent-Length: 90\r\n\r\n{\"error\":"))
	}))
	defer provider.Close()
	refusedStart(t, f, colleague, own, nil, func() (int, []byte, error) {
		return NewGateway(f.br.Key, f.br.AppID, false).Forward(context.Background(), &Listing{AppID: "prov-1", URL: provider.URL},
			http.MethodPost, "/api/sandbox/"+own.SandboxID+"/start", nil, []byte(`{}`))
	})
}

func TestWhatRefusesAStart(t *testing.T) {
	broken := errors.New("unexpected EOF")
	for _, tc := range []struct {
		status int
		err    error
		want   bool
	}{
		{0, ErrRequestUnsent, true},
		{0, ErrRequestUnanswered, false},
		{http.StatusOK, nil, false},
		{http.StatusOK, broken, false},
		{http.StatusConflict, nil, true},
		{http.StatusConflict, broken, true},
		{http.StatusServiceUnavailable, broken, true},
		{http.StatusInternalServerError, nil, false},
		{http.StatusBadGateway, broken, false},
	} {
		if got := startRefused(tc.status, tc.err); got != tc.want {
			t.Errorf("%d, %v: refused %v, want %v", tc.status, tc.err, got, tc.want)
		}
	}
}

// After an hour without an answer the clean-up forgets a wallet that has nothing open. That is how a wallet looks while a
// colleague starts its only sandbox, but until the provider has answered it is not forgotten.
func TestARefusedStartOfAPayerNobodyHasReadForAnHour(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	colleague := anotherWallet(t, f)
	w.users[colleague.addr] = userOf("acc-w", colleague.addr, 20_000_000)
	own := c.mustCreate(t, "acc-w")
	nothingAnswers(f, w)
	passes(t, f, wall, 10*time.Minute, 7)
	f.accounts.failFor.Store(0)
	w.err = nil
	was := f.keyState(t, own.KeyID)
	refusedStart(t, f, colleague, own, f.cleans(t), nil)
	if state := f.keyState(t, own.KeyID); !state.Usable || state.MarkedAt == 0 || state.WrittenAt != was.WrittenAt {
		t.Errorf("after the refusal: %+v, before the start %+v", state, was)
	}
	passes(t, f, wall, time.Minute, 1)
	if v := d1UsageVerdict(t, f, own, wall.Now()); v == "stop" {
		t.Error("the user of before still signs in with the wallet, and its sandbox is stopped")
	}
	nextSignsIn(w, c.addr)
	passes(t, f, wall, 6*time.Minute, 1)
	if v := d1UsageVerdict(t, f, own, wall.Now()); v != "stop" {
		t.Errorf("another signs in with the wallet, and the sandbox of the user of before is told to %s", v)
	}
}

// The same, and meanwhile the broker heard that another signs in with the wallet.
func TestARefusedStartOfAPayerWhoLeftMeanwhile(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	colleague := anotherWallet(t, f)
	w.users[colleague.addr] = userOf("acc-w", colleague.addr, 20_000_000)
	own := c.mustCreate(t, "acc-w")
	nothingAnswers(f, w)
	passes(t, f, wall, 10*time.Minute, 7)
	f.accounts.failFor.Store(0)
	w.err = nil
	refusedStart(t, f, colleague, own, func() {
		f.cleans(t)()
		nextSignsIn(w, c.addr)
		c.do(t, http.MethodGet, "/api/sandbox", nil)
	}, nil)
	if state := f.keyState(t, own.KeyID); state.Usable || state.MarkedAt == 0 {
		t.Errorf("after the refusal: %+v", state)
	}
}

// The sandbox of a key that pays no longer is stopped, and a colleague's refused start of it changes nothing about that,
// though the account service is gone when the provider answers.
func TestARefusedStartDoesNotLetARevokedKeyPayAgain(t *testing.T) {
	f, w, c, colleague, wall, own := twoKeys(t)
	setRevoked(f, c.addr, true)
	c.do(t, http.MethodGet, "/api/sandbox", nil)
	refusedStart(t, f, colleague, own, func() { nothingAnswers(f, w) }, nil)
	if v := d1UsageVerdict(t, f, own, wall.Now()); v != "stop" {
		t.Errorf("the sandbox of the revoked key is told to %s", v)
	}
}

// Nobody can look up a key whose wallet no order names: a mark on it would never go, and after a day without an answer
// its sandbox would be stopped.
func TestARefusedStartOfAnOrderWithoutAWallet(t *testing.T) {
	f, _, _, colleague, wall, own := twoKeys(t)
	if _, err := f.store.db.Exec(`UPDATE orders SET key_address=''`); err != nil {
		t.Fatal(err)
	}
	refusedStart(t, f, colleague, own, nil, nil)
	passes(t, f, wall, 10*time.Minute, 150)
	if v := d1UsageVerdict(t, f, own, wall.Now()); v == "stop" {
		t.Error("the sandbox of a key that may be used is stopped a day after a colleague's refused start")
	}
}

// A key that the feed named and that nobody can read since then may go on for a day, however often a colleague's start
// of its sandbox is refused meanwhile.
func TestARefusedStartGivesAKeyNoOtherDay(t *testing.T) {
	f, w, c, colleague, wall, own := twoKeys(t)
	f.accounts.lookupHook = func(address string) (Key, error) {
		if address == c.addr {
			return Key{}, errors.New("no answer about this one")
		}
		return f.accounts.keys[address], nil
	}
	f.br.Accounts = &oneEvent{walletUsers: w, events: []AccountEvent{{Type: "key", KeyID: own.KeyID}}}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	passes(t, f, wall, time.Hour, 23)
	refusedStart(t, f, colleague, own, nil, nil)
	if v := d1UsageVerdict(t, f, own, wall.Now()); v == "stop" {
		t.Fatal("it is stopped before the day is over")
	}
	passes(t, f, wall, time.Hour, 2)
	if v := d1UsageVerdict(t, f, own, wall.Now()); v != "stop" {
		t.Errorf("25 hours after the feed named its key the sandbox is told to %s", v)
	}
}

// That a key pays no longer is written where its requests look and where the reports of its sandboxes do.
func TestARevokedKeyIsWrittenDownThoughOneStatementFails(t *testing.T) {
	f, w, c, _, _, own := twoKeys(t)
	setRevoked(f, c.addr, true)
	f.br.Store = &failsOnce{SQLiteStore: f.store, write: true}
	if code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil); code != http.StatusInternalServerError {
		t.Errorf("the list: %d %s", code, raw)
	}
	nothingAnswers(f, w)
	if state := f.keyState(t, own.KeyID); state.WrittenAt == 0 || state.Usable {
		t.Errorf("the state of the revoked key: %+v", state)
	}
}

// Nobody says any more who signs in with a wallet. After an hour a colleague's start of its sandbox is refused, and the
// clean-up comes in between: the wallet's day goes on from the last answer about it.
func TestARefusedStartLeavesAWalletItsDay(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	colleague := anotherWallet(t, f)
	registerKey(f, colleague.addr, "acc-w", "pr-two", "key-two")
	own := c.mustCreate(t, "acc-w")
	passes(t, f, wall, time.Minute, 1)
	w.err = ErrWalletsNotAnswered
	passes(t, f, wall, 10*time.Minute, 7)
	refusedStart(t, f, colleague, own, f.cleans(t), nil)
	if hours := f.runsOn(t, wall, own); hours < 20 || hours > 24 {
		t.Errorf("the sandbox runs on for %d hours after the refused start", hours)
	}
}

// The same for registered keys that nobody can read: one that the feed named keeps the age of its mark, and one that was
// revoked stays so.
func TestARefusedStartLeavesAKeyWhatIsKnownOfIt(t *testing.T) {
	unread := func(f *userFixture, c *d11Caller) {
		f.accounts.lookupHook = func(address string) (Key, error) {
			if address == c.addr {
				return Key{}, errors.New("no answer about this one")
			}
			return f.accounts.keys[address], nil
		}
	}
	f, w, c, colleague, wall, own := twoKeys(t)
	unread(f, c)
	f.br.Accounts = &oneEvent{walletUsers: w, events: []AccountEvent{{Type: "key", KeyID: own.KeyID}}}
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Fatal(err)
	}
	passes(t, f, wall, time.Hour, 20)
	refusedStart(t, f, colleague, own, f.cleans(t), nil)
	if hours := f.runsOn(t, wall, own); hours > 4 {
		t.Errorf("20 hours after the feed named its key a start was refused, and the sandbox runs on for %d more", hours)
	}

	f, _, c, colleague, wall, own = twoKeys(t)
	setRevoked(f, c.addr, true)
	passes(t, f, wall, 6*time.Minute, 1)
	unread(f, c)
	passes(t, f, wall, 10*time.Minute, 12)
	refusedStart(t, f, colleague, own, f.cleans(t), nil)
	if v := d1UsageVerdict(t, f, own, wall.Now()); v != "stop" {
		t.Errorf("the sandbox of a key that is known to be revoked is told to %s after a refused start", v)
	}
}

// The broker was down for over an hour. A colleague starts a sandbox that runs before anybody has read its payer again,
// the first clean-up comes in between, and the provider refuses: its payer may pay as before.
func TestARefusedStartAfterTheBrokerWasDown(t *testing.T) {
	f, _, _, colleague, wall, own := twoKeys(t)
	passes(t, f, wall, time.Minute, 1)
	wall.advance(70 * time.Minute)
	f.br = restarted(f)
	refusedStart(t, f, colleague, own, f.cleans(t), nil)
	if v := d1UsageVerdict(t, f, own, wall.Now()); v == "stop" {
		t.Error("a sandbox whose payer may pay is stopped")
	}
}

// For most of a day nobody has said who signs in with a wallet. It is answered while a colleague's start of its sandbox is
// under way, and that start is refused: the day begins with that answer.
func TestARefusedStartTakesInWhatWasHeardOfAWallet(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	colleague := anotherWallet(t, f)
	registerKey(f, colleague.addr, "acc-w", "pr-two", "key-two")
	own := c.mustCreate(t, "acc-w")
	passes(t, f, wall, time.Minute, 1)
	w.err = errors.New("no answer")
	passes(t, f, wall, time.Hour, 22)
	refusedStart(t, f, colleague, own, func() {
		w.err = nil
		c.do(t, http.MethodGet, "/api/sandbox", nil)
		w.err = errors.New("no answer")
	}, nil)
	if hours := f.runsOn(t, wall, own); hours < 22 || hours > 24 {
		t.Errorf("the wallet was answered during the refused start, and its sandbox runs on for %d hours", hours)
	}
}

// A start that is written down as late as the clean-up lets it, right before it deletes, still counts.
func TestTheCleanUpHearsOfAStartThatHasJustBegun(t *testing.T) {
	f, _, _, _, wall, own := twoKeys(t)
	wall.advance(2 * time.Hour)
	now, started := wall.Now().Unix(), false
	f.store.cleanHook = func() error {
		if started {
			return nil
		}
		started = true
		_, err := f.store.StartOrder(context.Background(), own.ID, TripleVerdict{AccountID: own.AccountID, PrincipalID: "pr-two", KeyID: "key-two",
			Serve: true, RefreshedAt: now, WrittenAt: now}, KeyState{KeyID: "key-two", Usable: true, BegunAt: now}, "0xanother", "", 0, now)
		return err
	}
	for _, query := range []string{cleanTripleVerdictsQuery, cleanKeyStatesQuery} {
		if _, err := f.store.cleanPayerRowsBatch(context.Background(), query, now); err != nil {
			t.Fatal(err)
		}
		f.store.EndStart(own.ID)
		started = false
		if _, err := f.store.db.Exec(`UPDATE orders SET principal_id=?, key_id=?`, own.PrincipalID, own.KeyID); err != nil {
			t.Fatal(err)
		}
	}
	f.store.cleanHook = nil
	var rows int
	if err := f.store.db.QueryRow(`SELECT (SELECT COUNT(*) FROM triple_verdicts WHERE key_id=?1)+(SELECT COUNT(*) FROM key_states WHERE key_id=?1)`, own.KeyID).
		Scan(&rows); err != nil || rows != 2 {
		t.Errorf("%d of the 2 rows of who paid before are left: %v", rows, err)
	}
}

// Once a start is over, taken or refused, whoever has nothing open is forgotten as ever.
func TestAPayerIsForgottenAfterTheStart(t *testing.T) {
	f, _, c, colleague, wall, own := twoKeys(t)
	if code, raw := colleague.do(t, http.MethodPost, "/api/sandbox/"+own.SandboxID+"/start", nil); code != http.StatusOK {
		t.Fatalf("the colleague's start: %d %s", code, raw)
	}
	wall.advance(2 * time.Hour)
	f.cleans(t)()
	if _, known, err := f.store.StoredKeyState(context.Background(), own.KeyID); known || err != nil {
		t.Errorf("the state of a key that has nothing open is still there: %v", err)
	}
	refusedStart(t, f, c, orderOf(t, f, own.AccountID, own.SandboxID), nil, nil)
	if _, err := f.store.db.Exec(`UPDATE orders SET state='closed'`); err != nil {
		t.Fatal(err)
	}
	wall.advance(2 * time.Hour)
	f.cleans(t)()
	if _, known, err := f.store.StoredKeyState(context.Background(), "key-two"); known || err != nil {
		t.Errorf("the state of a key whose sandbox is gone is still there: %v", err)
	}
}

// Whoever sent a refused start pays when it cannot be taken back, and an operator hears of it.
func TestARefusedStartThatCannotBeTakenBackRaisesAnAlert(t *testing.T) {
	f, _, _, colleague, _, own := twoKeys(t)
	alerts := &recordingAlerter{}
	f.br.Alerter = alerts
	f.br.Store = &undoFails{SQLiteStore: f.store, times: 99}
	f.br.ProviderGateway = forwardFunc(func(context.Context, *Listing, string, string, []byte, []byte) (int, []byte, error) {
		return http.StatusServiceUnavailable, []byte(`{}`), nil
	})
	colleague.do(t, http.MethodPost, "/api/sandbox/"+own.SandboxID+"/start", nil)
	if len(alerts.alerts) != 1 || alerts.alerts[0].kind != alert.KindStartNotTakenBack {
		t.Fatalf("alerts: %+v", alerts.alerts)
	}
	if d := alerts.alerts[0].details; d["sandbox"] != own.SandboxID || d["payer_before"] != own.KeyID {
		t.Errorf("the alert names %v", d)
	}
}

// leaves is a store that is locked while the last answer is written, and by then the client has left.
type leaves struct {
	*SQLiteStore
	gone context.CancelFunc
}

func (s *leaves) StoreLastKey(context.Context, LastKey) error {
	s.gone()
	return errors.New("database is locked")
}

func TestARevokedKeyIsWrittenDownThoughItsClientHasLeft(t *testing.T) {
	f, w, c, _, _, own := twoKeys(t)
	setRevoked(f, c.addr, true)
	ctx, gone := context.WithCancel(context.Background())
	defer gone()
	f.br.Store = &leaves{SQLiteStore: f.store, gone: gone}
	req := httptest.NewRequest(http.MethodGet, "/api/sandbox", nil).WithContext(ctx)
	for k, v := range f.signUserReq(t, http.MethodGet, "/api/sandbox", nil, c.key) {
		req.Header.Set(k, v)
	}
	f.br.Handler().ServeHTTP(httptest.NewRecorder(), req)
	nothingAnswers(f, w)
	if state := f.keyState(t, own.KeyID); state.Usable {
		t.Errorf("the state of the revoked key: %+v", state)
	}
}
