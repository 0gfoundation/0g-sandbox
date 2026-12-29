package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

// A wallet can come to sign in somebody else. What the broker has heard of that counts at once, whoever heard it: the
// pass, a request, or one that was answered in another order than it was asked in.

func lists(t *testing.T, c *d11Caller, sandbox string) bool {
	t.Helper()
	code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil)
	if code != http.StatusOK {
		t.Fatalf("the list: %d %s", code, raw)
	}
	return strings.Contains(string(raw), sandbox)
}

func TestWhatARequestHeardOfTheNextUserCountsWhenNothingAnswers(t *testing.T) {
	next := func(f *userFixture, w *walletUsers) { w.users[f.addr] = userOf("acc-next", f.addr, 20_000_000) }
	nobody := func(f *userFixture, w *walletUsers) { delete(w.users, f.addr) }
	company := func(f *userFixture, w *walletUsers) { registerKey(f, f.addr, "acc-co", "pr-member", "key-member") }
	nothingSaysWho := func(f *userFixture, w *walletUsers) { w.err = errors.New("503") }
	late := func(f *userFixture, w *walletUsers) { f.br.Accounts = &lateWallets{w, 2100 * time.Millisecond} }
	type change = func(f *userFixture, w *walletUsers)
	for _, tc := range []struct {
		name    string
		changes []change // each is heard by a request
		down    change
		short   bool // it answers, but later than a request waits
	}{
		{"the next user, then a key, and who signs in cannot be asked", []change{next, company}, nothingSaysWho, false},
		{"the next user, then a key, and nothing answers", []change{next, company}, nothingAnswers, false},
		{"the next user, then a key, and the answer takes too long", []change{next, company}, late, true},
		{"a key, then the next user, and nothing answers", []change{company, next}, nothingAnswers, false},
		{"a key, then nobody, and nothing answers", []change{company, nobody}, nothingAnswers, false},
		{"nobody, then a key, and nothing answers", []change{nobody, company}, nothingAnswers, false},
		{"the next user, and nothing answers", []change{next}, nothingAnswers, false},
		{"nobody, and nothing answers", []change{nobody}, nothingAnswers, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, wall := walletFixture(t)
			f.addr = c.addr
			own := c.mustCreate(t, "acc-w")
			for i, change := range tc.changes {
				change(f, w)
				code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil)
				if shown, theirs := strings.Contains(string(raw), own.SandboxID), w.users[c.addr].AccountID == "acc-w"; shown != theirs {
					t.Fatalf("change %d, with a fresh answer: seen %v, want %v: %d %s", i+1, shown, theirs, code, raw)
				}
			}
			if v := d1UsageVerdict(t, f, own, wall.Now()); v != "stop" {
				t.Errorf("it is told to %s", v)
			}
			tc.down(f, w)
			for _, hours := range []time.Duration{0, 22 * time.Hour} {
				if wall.advance(hours); hours > 0 {
					if tc.short {
						return
					}
					f.br.RefreshOpenOrderTriples(context.Background())
				}
				for _, r := range append(everyRequestAbout(own.SandboxID), [2]string{http.MethodPost, "/api/toolbox/" + own.SandboxID + "/toolbox/process/execute"}) {
					code, raw := c.do(t, r[0], r[1], nil)
					if strings.Contains(string(raw), own.SandboxID) || r[1] != "/api/sandbox" && code != http.StatusNotFound && code != http.StatusServiceUnavailable {
						t.Errorf("after %s: %s %s: %d %.160s", hours, r[0], r[1], code, raw)
					}
				}
			}
			if o := orderOf(t, f, "acc-w", own.SandboxID); o.State != OrderOpen {
				t.Errorf("the order is %s", o.State)
			}
		})
	}
}

// A wallet that comes back to its user is theirs again, with all they ordered with it.
func TestAWalletThatComesBackToItsUserHasItsSandboxesAgain(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	own := c.mustCreate(t, "acc-w")
	user := w.users[c.addr]
	w.users[c.addr] = userOf("acc-next", c.addr, 20_000_000)
	if lists(t, c, own.SandboxID) {
		t.Fatal("the next user sees it")
	}
	wall.advance(time.Minute)
	w.users[c.addr] = user
	if !lists(t, c, own.SandboxID) {
		t.Fatal("its user does not see it")
	}
	if v := d1UsageVerdict(t, f, own, wall.Now()); v != "continue" {
		t.Errorf("it is told to %s", v)
	}
	registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
	if !lists(t, c, own.SandboxID) {
		t.Fatal("a key by then: its user does not see it")
	}
	nothingAnswers(f, w)
	if !lists(t, c, own.SandboxID) {
		t.Error("a key by then, and nothing answers: the last answer does not count")
	}
}

type countedUsers struct {
	*SQLiteStore
	writes int
}

func (s *countedUsers) StoreWalletUser(ctx context.Context, address string, user LastKey, cursor, now int64) error {
	s.writes++
	return s.SQLiteStore.StoreWalletUser(ctx, address, user, cursor, now)
}

func TestARequestWritesWhoSignsInOnlyWhenItHearsSomethingNew(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	own := c.mustCreate(t, "acc-w")
	counted := &countedUsers{SQLiteStore: f.store}
	f.br.Store = counted
	for i, want := range []int{0, 0, 1, 1} {
		if i == 2 {
			w.users[c.addr] = userOf("acc-next", c.addr, 20_000_000)
		}
		wall.advance(time.Minute)
		lists(t, c, own.SandboxID)
		if counted.writes != want {
			t.Errorf("after request %d it was written %d times, want %d", i+1, counted.writes, want)
		}
	}
}

// heldAnswer keeps the first answer about a wallet back until it is let go.
type heldAnswer struct {
	*walletUsers
	ofKey   bool // that about the key at the address instead
	hold    chan struct{}
	arrived chan struct{}
}

func (h *heldAnswer) LookupWallet(ctx context.Context, address string) (Key, error) {
	user, err := h.walletUsers.LookupWallet(ctx, address)
	if !h.ofKey {
		h.wait()
	}
	return user, err
}

func (h *heldAnswer) LookupKey(ctx context.Context, address string) (Key, error) {
	key, err := h.walletUsers.LookupKey(ctx, address)
	if h.ofKey {
		h.wait()
	}
	return key, err
}

func (h *heldAnswer) wait() {
	if hold := h.hold; hold != nil {
		h.hold = nil
		close(h.arrived)
		<-hold
	}
}

// The question of the one request is asked before that of the other and answered after it: both go by what the other
// one heard.
func TestARequestGoesOnWithTheAnswerToTheLaterQuestion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(t *testing.T) (*userFixture, *walletUsers, *d11Caller, *Order)
		ofKey bool
		now   func(f *userFixture, w *walletUsers, address string)
	}{
		{"another user signs in", func(t *testing.T) (*userFixture, *walletUsers, *d11Caller, *Order) {
			f, w, c, _ := walletFixture(t)
			return f, w, c, c.mustCreate(t, "acc-w")
		}, false, func(f *userFixture, w *walletUsers, address string) {
			w.users[address] = userOf("acc-next", address, 20_000_000)
		}},
		{"the key is revoked", func(t *testing.T) (*userFixture, *walletUsers, *d11Caller, *Order) {
			f, w, c, _, order := companyFixture(t)
			return f, w, c, order
		}, true, func(f *userFixture, _ *walletUsers, address string) { setRevoked(f, address, true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, order := tc.start(t)
			held := &heldAnswer{walletUsers: w, ofKey: tc.ofKey, hold: make(chan struct{}), arrived: make(chan struct{})}
			release := held.hold
			f.br.Accounts = held
			type answer struct {
				code int
				raw  []byte
			}
			first := make(chan answer, 1)
			go func() {
				code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil)
				first <- answer{code, raw}
			}()
			<-held.arrived
			tc.now(f, w, c.addr)
			if lists(t, c, order.SandboxID) {
				t.Error("the later request lists it")
			}
			close(release)
			if got := <-first; got.code != http.StatusOK || strings.Contains(string(got.raw), order.SandboxID) {
				t.Errorf("the earlier request: %d %.200s", got.code, got.raw)
			}
		})
	}
}

func TestAnAnswerThatComesLateIsNotStoredOverWhatCameAfter(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	other := anotherWallet(t, f)
	w.users[other.addr] = userOf("acc-w", other.addr, 20_000_000)
	own := other.mustCreate(t, "acc-w")
	held := &heldAnswer{walletUsers: w, hold: make(chan struct{}), arrived: make(chan struct{})}
	release := held.hold
	f.br.Accounts = held
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.do(t, http.MethodGet, "/api/sandbox", nil)
	}()
	<-held.arrived
	wall.advance(time.Second)
	user := w.users[c.addr]
	delete(w.users, c.addr)
	if code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil); code != http.StatusForbidden || codeOf(raw) != "unknown_key" {
		t.Fatalf("nobody signs in with it: %d %s", code, raw)
	}
	close(release)
	<-done
	nothingAnswers(f, w)
	wall.advance(time.Second)
	for range 2 { // the second time after a restart
		for _, r := range everyRequestAbout(own.SandboxID) {
			if code, raw := c.do(t, r[0], r[1], nil); code != http.StatusServiceUnavailable {
				t.Errorf("%s %s: %d %.120s", r[0], r[1], code, raw)
			}
		}
		f.br = restarted(f)
	}
	// Whoever signs in with it again is served, and that answer counts.
	f.accounts.failFor.Store(0)
	w.err, w.users[c.addr] = nil, user
	if !lists(t, c, own.SandboxID) {
		t.Error("its user is not served")
	}
	nothingAnswers(f, w)
	if !lists(t, c, own.SandboxID) {
		t.Error("the last answer does not count")
	}
}

// A wallet that has ordered nothing itself is not read again by the pass, and nobody tells the broker when its user gives
// it up. By the last answer it sees the account's sandboxes for ten minutes; the wallet that ordered one does for a day.
func TestTheLastAnswerAboutAWalletThatIsNotReadAgainDoesNotCountForLong(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	other := anotherWallet(t, f)
	w.users[other.addr] = userOf("acc-w", other.addr, 20_000_000)
	order := other.mustCreate(t, "acc-w")
	lists(t, c, order.SandboxID)
	lists(t, other, order.SandboxID)
	nothingAnswers(f, w)
	for _, tc := range []struct {
		after            time.Duration
		orderer, another bool
	}{{0, true, true}, {10 * time.Minute, true, true}, {time.Second, true, false}, {23 * time.Hour, true, false}, {time.Hour, false, false}} {
		wall.advance(tc.after)
		for who, sees := range map[*d11Caller]bool{other: tc.orderer, c: tc.another} {
			code, raw := who.do(t, http.MethodGet, "/api/sandbox", nil)
			if got := strings.Contains(string(raw), order.SandboxID); got != sees || !sees && code != http.StatusServiceUnavailable {
				t.Errorf("%s later, by the wallet that ordered it %v: %d %.80s", tc.after, who == other, code, raw)
			}
		}
	}
}

func TestTheAccountShowsWhatTheListShows(t *testing.T) {
	f, w, c, _ := walletFixture(t)
	own := c.mustCreate(t, "acc-w")
	registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
	company := c.mustCreate(t, "acc-co")
	account := func() map[string]any {
		t.Helper()
		code, raw := c.do(t, http.MethodGet, "/v1/account", nil)
		var body map[string]any
		if err := json.Unmarshal(raw, &body); code != http.StatusOK || err != nil {
			t.Fatalf("%d %s", code, raw)
		}
		return body
	}
	body, paidBy := account(), map[any]any{}
	for _, sb := range body["sandboxes"].([]any) {
		sb := sb.(map[string]any)
		paidBy[sb["id"]] = sb["account_id"]
	}
	if len(paidBy) != 2 || paidBy[own.SandboxID] != "acc-w" || paidBy[company.SandboxID] != nil {
		t.Errorf("the account's sandboxes and who pays: %v", paidBy)
	}
	if body["account_id"] != "acc-co" || body["open_orders"] != float64(1) || body["running_hourly_micros"] != float64(appauth.HourlyCost(company.CPU, company.MemGB, company.DiskGB, &company.Rate)) {
		t.Errorf("what it says of the account that pays now: %v orders, %v an hour", body["open_orders"], body["running_hourly_micros"])
	}
	w.err = errors.New("503")
	delete(w.users, c.addr)
	if n := len(account()["sandboxes"].([]any)); n != 2 {
		t.Errorf("%d sandboxes by the last answer", n)
	}
}

func TestASandboxIsListedOnceWhenItsWalletBecomesAKeyOfTheSameAccount(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	own := c.mustCreate(t, "acc-w")
	registerKey(f, c.addr, "acc-w", "pr-acc-w", "key-w")
	passes(t, f, wall, 11*time.Minute, 1)
	asked := w.asked.Load()
	code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil)
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); code != http.StatusOK || err != nil {
		t.Fatalf("%d %s", code, raw)
	}
	if len(rows) != 1 || rows[0]["id"] != own.SandboxID || rows[0]["account_id"] != nil {
		t.Errorf("the list: %s", raw)
	}
	if w.asked.Load() != asked {
		t.Error("it was asked who signs in, for nothing")
	}
}

func TestTheAlertNamesTheDayAfterTheLastAnswerAboutAWallet(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	told := &recordingAlerter{}
	f.br.SetAlerter(told)
	key := anotherWallet(t, f)
	registerKey(f, key.addr, "acc-co", "pr-member", "key-member")
	key.mustCreate(t, "acc-co")
	order := c.mustCreate(t, "acc-w")
	passes(t, f, wall, 10*time.Minute, 1)
	last := wall.Now()
	w.err = ErrWalletsNotAnswered
	passes(t, f, wall, 30*time.Minute, 8)
	told.mu.Lock()
	defer told.mu.Unlock()
	if len(told.alerts) == 0 {
		t.Fatal("no alert")
	}
	latest := told.alerts[len(told.alerts)-1].details
	if at, _ := latest["first_stop_at"].(int64); at != last.Unix()+86400 || latest["first_order"] != order.ID {
		t.Errorf("first stop %v (%s after the last answer) of %v, want a day after it, of %s", latest["first_stop_at"], time.Duration(at-last.Unix())*time.Second, latest["first_order"], order.ID)
	}
}

// While nobody pays for a wallet its permission is not what is missing: another one could not be given.
func TestAPermissionStaysWhileNobodyPays(t *testing.T) {
	revokedKey := func(f *userFixture, w *walletUsers) {
		delete(w.users, f.addr)
		registerKey(f, f.addr, "acc-co", "pr-member", "key-member")
		setRevoked(f, f.addr, true)
	}
	for _, tc := range []struct {
		name   string
		change func(f *userFixture, w *walletUsers)
		code   string
	}{
		{"nobody signs in with the wallet", func(f *userFixture, w *walletUsers) { delete(w.users, f.addr) }, "unknown_key"},
		{"its key may not be used", revokedKey, "key_not_usable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, app := appFixture(t)
			delete(f.accounts.keys, f.addr)
			app.allow(t, f.key)
			tc.change(f, w)
			if code, _, raw := app.create(t); code != http.StatusForbidden || !strings.Contains(raw, tc.code) {
				t.Errorf("the app's create: %d %s", code, raw)
			}
			if known, listed := app.seen(t, f.key); !known || len(listed) != 1 || !listed[0] {
				t.Errorf("shown to the app: %v, to the owner: %v", known, listed)
			}
			w.users[f.addr] = userOf("acc-next", f.addr, 20_000_000)
			if known, listed := app.seen(t, f.key); known || len(listed) != 1 || listed[0] {
				t.Errorf("somebody else pays. shown to the app: %v, to the owner: %v", known, listed)
			}
		})
	}
}

type failingWord struct {
	*SQLiteStore
	fails int
}

func (s *failingWord) SetWalletsAnswered(ctx context.Context) error {
	if s.fails > 0 {
		s.fails--
		return errors.New("database is locked")
	}
	return s.SQLiteStore.SetWalletsAnswered(ctx)
}

func TestThatWalletsAreAnsweredIsWrittenUntilItIsStored(t *testing.T) {
	f, w, c, _ := walletFixture(t)
	f.br.Store = &failingWord{f.store, 1}
	for range 2 {
		if code, raw := c.do(t, http.MethodGet, "/v1/account", nil); code != http.StatusOK {
			t.Fatalf("%d %s", code, raw)
		}
	}
	f.br.Store = f.store
	f.br = restarted(f)
	w.err = ErrWalletsNotAnswered
	if code, raw := c.do(t, http.MethodPost, "/api/sandbox", createBody(f, nil)); code != http.StatusServiceUnavailable {
		t.Errorf("a create after the restart: %d %s", code, raw)
	}
}

// An app sees all it ordered for a wallet. What it ordered while somebody else signed in with it says why it stands still.
func TestAnAppsListSaysWhyAFormerUsersSandboxIsStopped(t *testing.T) {
	f, w, app := appFixture(t)
	delete(f.accounts.keys, f.addr)
	app.allow(t, f.key)
	code, former, raw := app.create(t)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	w.users[f.addr] = userOf("acc-next", f.addr, 20_000_000)
	app.allow(t, f.key)
	code, next, raw := app.create(t)
	if code != http.StatusOK {
		t.Fatalf("for the next user: %d %s", code, raw)
	}
	order := orderOf(t, f, "acc-w", former)
	if v := d1UsageVerdict(t, f, order, f.br.Now()); v != "stop" {
		t.Fatalf("it is told to %s", v)
	}
	path := "/api/sandbox?on_behalf_of=" + f.addr
	_, body := g2Call(t, f, http.MethodGet, path, nil, g2Sign(t, f, http.MethodGet, path, nil, app.key, "", nil))
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	why := map[any]any{}
	for _, row := range rows {
		why[row["id"]] = row["stop_reason"]
	}
	if len(why) != 2 || why[former] != "key_unusable" || why[next] != nil {
		t.Errorf("the reasons: %v", why)
	}
}
