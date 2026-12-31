package acctbroker

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
)

// An address can stand for two payers over its life: a key registered at it, mostly a company's, and whoever signs in
// with the wallet. These tests keep the two apart.

func anotherWallet(t *testing.T, f *userFixture) *d11Caller {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return &d11Caller{f: f, key: key, addr: strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())}
}

func registerKey(f *userFixture, address, account, principal, id string) {
	f.accounts.keys[address] = Key{AccountID: account, PrincipalID: principal, KeyID: id, Role: "member", Products: []string{"sandbox"}}
	f.accounts.verdicts[account+"/"+principal+"/"+id] = Verdict{Serve: true, Scopes: []Scope{{Kind: "account", ID: account, LeftMicros: left(1_000_000_000)}}}
}

func setRevoked(f *userFixture, address string, revoked bool) {
	key := f.accounts.keys[address]
	key.Suspended = revoked
	f.accounts.keys[address] = key
}

// companyFixture: the wallet c is a member's key of the company acc-co, another member runs a sandbox there.
func companyFixture(t *testing.T) (*userFixture, *walletUsers, *d11Caller, *clockBox, *Order) {
	t.Helper()
	f, w, c, wall := walletFixture(t)
	boss := anotherWallet(t, f)
	registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
	registerKey(f, boss.addr, "acc-co", "pr-boss", "key-boss")
	order := boss.mustCreate(t, "acc-co")
	if code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil); code != http.StatusOK || !strings.Contains(string(raw), order.SandboxID) {
		t.Fatalf("the member's list: %d %s", code, raw)
	}
	return f, w, c, wall, order
}

func passes(t *testing.T, f *userFixture, wall *clockBox, every time.Duration, times int) {
	t.Helper()
	for range times {
		wall.advance(every)
		if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func nothingAnswers(f *userFixture, w *walletUsers) {
	f.accounts.failFor.Store(1)
	w.err = errors.New("no answer")
}

func everyRequestAbout(sandbox string) [][2]string {
	path := "/api/sandbox/" + sandbox
	return [][2]string{{http.MethodGet, "/api/sandbox"}, {http.MethodGet, path}, {http.MethodPost, path + "/ssh-access"},
		{http.MethodPost, path + "/stop"}, {http.MethodPost, path + "/archive"}, {http.MethodDelete, path}}
}

type lateWallets struct {
	*walletUsers
	wait time.Duration
}

func (l *lateWallets) LookupWallet(ctx context.Context, address string) (Key, error) {
	select {
	case <-ctx.Done():
		return Key{}, ctx.Err()
	case <-time.After(l.wait):
	}
	return l.walletUsers.LookupWallet(ctx, address)
}

func TestAKeyThatMayNotBeUsedIsNoStoredAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *userFixture, w *walletUsers)
		want   int
		code   string
	}{
		{"nobody was ever told of wallets", func(f *userFixture, w *walletUsers) { w.err = ErrWalletsNotAnswered }, http.StatusForbidden, "key_not_usable"},
		{"not told any more", func(f *userFixture, w *walletUsers) {
			f.br.walletsAnswered.Store(true)
			w.err = ErrWalletsNotAnswered
		}, http.StatusServiceUnavailable, "account_unavailable"},
		{"the question fails", func(f *userFixture, w *walletUsers) { w.err = errors.New("503") }, http.StatusServiceUnavailable, "account_unavailable"},
		{"the address is unknown by now", func(f *userFixture, w *walletUsers) {
			f.accounts.lookupHook = func(string) (Key, error) { return Key{}, ErrKeyUnknown }
			w.err = errors.New("503")
		}, http.StatusServiceUnavailable, "account_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, wall, order := companyFixture(t)
			setRevoked(f, c.addr, true)
			tc.change(f, w)
			for _, hours := range []time.Duration{0, 23 * time.Hour} {
				wall.advance(hours)
				for _, r := range everyRequestAbout(order.SandboxID) {
					if code, raw := c.do(t, r[0], r[1], nil); code != tc.want || codeOf(raw) != tc.code {
						t.Errorf("after %s, %s %s: %d %s, want %d %s", hours, r[0], r[1], code, raw, tc.want, tc.code)
					}
				}
			}
		})
	}
}

// The wallet of a revoked key pays from its user's own account. While it cannot be asked about, that answer counts.
func TestTheWalletGoesByItsOwnStoredAnswer(t *testing.T) {
	f, w, c, wall, order := companyFixture(t)
	setRevoked(f, c.addr, true)
	own := c.mustCreate(t, "acc-w")
	w.err = errors.New("503")
	for range 2 {
		wall.advance(11 * time.Hour)
		code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil)
		if code != http.StatusOK || !strings.Contains(string(raw), own.SandboxID) || strings.Contains(string(raw), order.SandboxID) {
			t.Fatalf("the list: %d %s", code, raw)
		}
		if code, raw := c.do(t, http.MethodPost, "/api/sandbox/"+own.SandboxID+"/stop", nil); code != http.StatusOK {
			t.Fatalf("the stop: %d %s", code, raw)
		}
	}
}

func TestARevokedKeysSandboxStopsAtTheNextReport(t *testing.T) {
	f, _, c, wall, _ := companyFixture(t)
	order := c.mustCreate(t, "acc-co")
	setRevoked(f, c.addr, true)
	if v := d1UsageVerdict(t, f, order, wall.Now()); v != "continue" {
		t.Fatalf("before anybody has read it: %s", v)
	}
	if code, raw := c.do(t, http.MethodGet, "/v1/account", nil); code != http.StatusOK || !strings.Contains(string(raw), "acc-w") {
		t.Fatalf("the wallet's account: %d %s", code, raw)
	}
	wall.advance(time.Minute)
	if v := d1UsageVerdict(t, f, order, wall.Now()); v != "stop" {
		t.Fatalf("after a request has read it: %s", v)
	}
}

// The account service takes its time for the first question about a wallet. That is no reason to go by an older answer.
func TestASlowAnswerAboutTheWalletIsWaitedFor(t *testing.T) {
	f, w, c, _, order := companyFixture(t)
	setRevoked(f, c.addr, true)
	f.br.Accounts = &lateWallets{w, 2100 * time.Millisecond}
	if code, raw := c.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/ssh-access", nil); code != http.StatusNotFound {
		t.Fatalf("the way into the company's sandbox: %d %s", code, raw)
	}
}

func TestTheNextUserOfAWalletGetsNothingOfTheFormer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		happens func(w *walletUsers, address string)
		code    int
	}{
		{"somebody else signs in with it", func(w *walletUsers, a string) { w.users[a] = userOf("acc-next", a, 20_000_000) }, http.StatusNotFound},
		{"nobody signs in with it", func(w *walletUsers, a string) { delete(w.users, a) }, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, wall := walletFixture(t)
			order := c.mustCreate(t, "acc-w")
			tc.happens(w, c.addr)
			passes(t, f, wall, 11*time.Minute, 2)
			if v := d1UsageVerdict(t, f, order, wall.Now()); v != "stop" {
				t.Fatalf("the former user's sandbox is told to %s", v)
			}
			nothingAnswers(f, w)
			for _, r := range everyRequestAbout(order.SandboxID) {
				if code, raw := c.do(t, r[0], r[1], nil); code != tc.code && !(r[1] == "/api/sandbox" && string(raw) == "[]") {
					t.Errorf("%s %s while nothing answers: %d %q", r[0], r[1], code, raw)
				}
			}
		})
	}
}

// No event says that a wallet has another user. When only that question fails, what a wallet ordered goes on for the
// account's day like everything else, and no longer.
func TestWhatAWalletOrderedEndsADayAfterTheLastAnswerAboutIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		lost bool // the place in the feed: every key counts as never read then
	}{{"not told any more", ErrWalletsNotAnswered, false}, {"the question fails", errors.New("500"), false}, {"and the feed's place was lost", errors.New("500"), true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, wall := walletFixture(t)
			told := &recordingAlerter{}
			f.br.SetAlerter(told)
			order := c.mustCreate(t, "acc-w")
			passes(t, f, wall, 10*time.Minute, 1)
			if tc.lost {
				if _, err := f.store.MoveFeedCursor(context.Background(), "", "9", wall.Now().Unix(), true, nil); err != nil {
					t.Fatal(err)
				}
			}
			w.err = tc.err
			passes(t, f, wall, 30*time.Minute, 2)
			if len(told.alerts) != 0 {
				t.Fatalf("alerts within the hour: %v", told.alerts)
			}
			passes(t, f, wall, 30*time.Minute, 2)
			if len(told.alerts) == 0 {
				t.Fatal("nobody is told that the question has failed for more than an hour")
			}
			passes(t, f, wall, time.Hour, 21)
			if v := d1UsageVerdict(t, f, order, wall.Now()); v != "continue" {
				t.Fatalf("after 23 hours it is told to %s", v)
			}
			passes(t, f, wall, time.Hour, 2)
			if v := d1UsageVerdict(t, f, order, wall.Now()); v != "stop" {
				t.Fatalf("after 25 hours it is told to %s", v)
			}
			w.err = nil
			passes(t, f, wall, 11*time.Minute, 1)
			if v := d1UsageVerdict(t, f, order, wall.Now()); v != "continue" {
				t.Fatalf("when the answers are back it is told to %s", v)
			}
		})
	}
}

// Both payers of an address can have sandboxes at the same time, and the pass reads both of them.
func TestTheStoredAnswerIsOfWhoPaysNow(t *testing.T) {
	stored := func(t *testing.T, f *userFixture, c *d11Caller, want string) {
		t.Helper()
		key, _, ok := f.br.storedKeyAnswer(c.addr)
		if !ok || key.KeyID != want {
			t.Fatalf("stored for the address: %q (usable: %v), want %q", key.KeyID, ok, want)
		}
	}
	each := func(t *testing.T, f *userFixture, c *d11Caller, wall *clockBox, want string) {
		t.Helper()
		for range 6 {
			passes(t, f, wall, 11*time.Minute, 1)
			stored(t, f, c, want)
		}
	}
	t.Run("the key, while the wallet's own sandbox is still there", func(t *testing.T) {
		f, _, c, wall := walletFixture(t)
		c.mustCreate(t, "acc-w")
		registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
		c.mustCreate(t, "acc-co")
		each(t, f, c, wall, "key-member")
	})
	t.Run("the key, though it has no sandbox", func(t *testing.T) {
		f, _, c, wall := walletFixture(t)
		c.mustCreate(t, "acc-w")
		registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
		c.do(t, http.MethodGet, "/api/sandbox", nil)
		each(t, f, c, wall, "key-member")
	})
	t.Run("the key, when the user gave the wallet up", func(t *testing.T) {
		f, w, c, wall := walletFixture(t)
		c.mustCreate(t, "acc-w")
		delete(w.users, c.addr)
		registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
		c.do(t, http.MethodGet, "/api/sandbox", nil)
		each(t, f, c, wall, "key-member")
	})
	t.Run("the wallet, while the sandbox of its revoked key is still there", func(t *testing.T) {
		f, _, c, wall := walletFixture(t)
		registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
		c.mustCreate(t, "acc-co")
		setRevoked(f, c.addr, true)
		c.mustCreate(t, "acc-w")
		each(t, f, c, wall, WalletKeyID("acc-w", c.addr))
	})
	t.Run("the key again, once it may be used again", func(t *testing.T) {
		f, _, c, wall := walletFixture(t)
		registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
		c.mustCreate(t, "acc-co")
		setRevoked(f, c.addr, true)
		c.mustCreate(t, "acc-w")
		setRevoked(f, c.addr, false)
		each(t, f, c, wall, "key-member")
	})
}

// heardStore is what the database has of the last answers.
func (f *userFixture) heardStore(t *testing.T, row string) LastKey {
	t.Helper()
	rows, err := f.store.AllLastKeys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rows[row]
}

// Of the answers about one row the one to the call that began last counts, in whichever order they come in and though
// all of it happens within a second; the key at an address and the user of the wallet are two rows.
func TestOfTwoAnswersTheOneToTheLaterCallCounts(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
	key, user, next, now := f.accounts.keys[c.addr], w.users[c.addr], userOf("acc-next", c.addr, 1), wall.Now().Unix()
	revoked := key
	revoked.Suspended = true
	of := walletRow(c.addr)
	for i, tc := range []struct {
		row        string
		key        Key
		call       int64
		overtaken  bool
		pays, user string // by then
	}{
		{c.addr, key, 2, false, "key-member", ""},
		{of, user, 3, false, "key-member", user.KeyID},
		{c.addr, revoked, 1, true, "key-member", user.KeyID},
		{of, next, 5, false, "key-member", next.KeyID},
		{of, user, 4, true, "key-member", next.KeyID},
		{of, Key{}, 4, true, "key-member", next.KeyID},
		{of, Key{}, 7, false, "key-member", ""},
		{of, user, 6, true, "key-member", ""},
		{c.addr, revoked, 9, false, "", ""},
		{c.addr, key, 8, true, "", ""},
		{of, user, 10, false, user.KeyID, user.KeyID},
		{c.addr, Key{}, 12, false, user.KeyID, user.KeyID},
		{c.addr, key, 11, true, user.KeyID, user.KeyID},
		{c.addr, key, 13, false, "key-member", user.KeyID},
	} {
		tc.key.Cursor = 100 + tc.call
		later, err := f.br.hear(tc.row, tc.key, tc.call, now, false)
		if err != nil || (later != nil) != tc.overtaken {
			t.Fatalf("%d: %+v %v, overtaken should be %v", i, later, err, tc.overtaken)
		}
		if later != nil {
			if key, err := later.answer(); key.Cursor != 101+tc.call || (err == nil) != (later.KeyID != "") {
				t.Errorf("%d: goes on with %+v %v", i, key, err)
			}
		}
		if stored := f.heardStore(t, tc.row); later != nil && (later.KeyID != stored.KeyID || later.Usable != stored.Usable) {
			t.Errorf("%d: goes by %+v, the database has %+v", i, later, stored)
		}
		pays, _, _ := f.br.storedKeyAnswer(c.addr)
		who, _ := f.br.lastUserOf(c.addr)
		if pays.KeyID != tc.pays || who.KeyID != tc.user {
			t.Errorf("%d: %q pays and %q signs in, want %q and %q", i, pays.KeyID, who.KeyID, tc.pays, tc.user)
		}
		after := restarted(f)
		pays, _, _ = after.storedKeyAnswer(c.addr)
		who, _ = after.lastUserOf(c.addr)
		if pays.KeyID != tc.pays || who.KeyID != tc.user {
			t.Errorf("%d, after a restart: %q pays and %q signs in, want %q and %q", i, pays.KeyID, who.KeyID, tc.pays, tc.user)
		}
	}
}

// slowUser keeps the first word about a wallet's user on its way into the database.
type slowUser struct {
	*SQLiteStore
	hold, began chan struct{}
}

func (s *slowUser) StoreWalletUser(ctx context.Context, address string, user LastKey, cursor, now int64) error {
	if hold := s.hold; hold != nil {
		s.hold = nil
		close(s.began)
		<-hold
	}
	return s.SQLiteStore.StoreWalletUser(ctx, address, user, cursor, now)
}

func TestTheWordsAboutAWalletAreWrittenInTheirOrder(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	slow := &slowUser{SQLiteStore: f.store, hold: make(chan struct{}), began: make(chan struct{})}
	hold, row, now := slow.hold, walletRow(c.addr), wall.Now().Unix()
	f.br.Store = slow
	var both sync.WaitGroup
	both.Add(2)
	go func() {
		defer both.Done()
		f.br.hear(row, w.users[c.addr], 1, now, false)
	}()
	<-slow.began
	go func() {
		defer both.Done()
		f.br.hear(row, userOf("acc-next", c.addr, 1), 2, now, false)
	}()
	time.Sleep(50 * time.Millisecond)
	close(hold)
	both.Wait()
	if stored := f.heardStore(t, row); stored.AccountID != "acc-next" || f.br.lastKeyOf(row).AccountID != "acc-next" {
		t.Errorf("the database has %q, the memory %q", stored.AccountID, f.br.lastKeyOf(row).AccountID)
	}
}

func TestThatNobodyIsThereOutlastsEveryCallAndIsForgottenThen(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	row := walletRow(c.addr)
	known := func() bool {
		f.br.lastKeysMu.Lock()
		defer f.br.lastKeysMu.Unlock()
		_, known := f.br.lastKeysRows[row]
		return known
	}
	delete(w.users, c.addr)
	c.do(t, http.MethodGet, "/api/sandbox", nil)
	if err := f.br.forgetNamed([]AccountEvent{{Type: "key", KeyID: "key-1"}}, false); err != nil {
		t.Fatal(err)
	}
	for _, wait := range []time.Duration{0, time.Minute, time.Minute} {
		wall.advance(wait)
		if f.br.tidyLastKeys(); !known() || len(f.br.lastKeysNamed) != 1 {
			t.Fatalf("forgotten, %s after the last look", wait)
		}
	}
	wall.advance(time.Second)
	if f.br.tidyLastKeys(); known() || len(f.br.lastKeysNamed) != 0 {
		t.Error("it is kept for good, for every wallet that ever asked and every key that the feed named")
	}
	w.users[c.addr] = userOf("acc-w", c.addr, 1)
	c.do(t, http.MethodGet, "/api/sandbox", nil)
	wall.advance(time.Hour)
	if f.br.tidyLastKeys(); !known() {
		t.Error("who signs in with a wallet is forgotten")
	}
}

func TestWhatWeWereToldIsNotTakenForNeverWhenItCannotBeRead(t *testing.T) {
	f, _, _, _ := walletFixture(t)
	if f.br.walletsWereAnswered() {
		t.Fatal("nobody has said anything about wallets yet")
	}
	if _, err := f.store.db.Exec(`DROP TABLE feed_state`); err != nil {
		t.Fatal(err)
	}
	if !f.br.walletsWereAnswered() {
		t.Fatal("a database that cannot be read says that nobody ever told us about wallets")
	}
}

func TestThatWalletsWereAnsweredOutlivesARestart(t *testing.T) {
	f, w, c, _ := walletFixture(t)
	delete(w.users, c.addr)
	if code, raw := c.do(t, http.MethodGet, "/v1/account", nil); code != http.StatusForbidden || codeOf(raw) != "unknown_key" {
		t.Fatalf("nobody signs in with it: %d %s", code, raw)
	}
	cursor, err := f.store.FeedCursor(context.Background())
	if err != nil || cursor != "" {
		t.Fatalf("the feed's place: %q %v", cursor, err)
	}
	f.br = restarted(f)
	w.err = ErrWalletsNotAnswered
	if code, raw := c.do(t, http.MethodGet, "/v1/account", nil); code != http.StatusServiceUnavailable || codeOf(raw) != "account_unavailable" {
		t.Fatalf("not told any more after the restart: %d %s", code, raw)
	}
}

type appOf struct {
	f    *userFixture
	key  *ecdsa.PrivateKey
	addr string
}

// allow has the wallet let the app order for it, as the wallet does it: with its signature.
func (a appOf) allow(t *testing.T, owner *ecdsa.PrivateKey) {
	t.Helper()
	if code, raw := a.askLeave(t, owner); code != http.StatusOK {
		t.Fatalf("the permission: %d %s", code, raw)
	}
}

func (a appOf) askLeave(t *testing.T, owner *ecdsa.PrivateKey) (int, []byte) {
	t.Helper()
	body := g2GrantBody([]string{"create", "start"}, g2Future())
	return g2Call(t, a.f, http.MethodPost, "/api/grants", body, g2Sign(t, a.f, http.MethodPost, "/api/grants", body, owner, a.addr, json.RawMessage(body)))
}

func (a appOf) create(t *testing.T) (int, string, string) {
	t.Helper()
	code, raw, _ := g3GranteeCreate(t, a.f, a.key, nil)
	var made struct {
		ID string `json:"id"`
	}
	json.Unmarshal(raw, &made)
	return code, made.ID, string(raw)
}

func (a appOf) start(t *testing.T, sandbox string) (int, string) {
	t.Helper()
	path := "/api/sandbox/" + sandbox + "/start"
	code, raw := g2Call(t, a.f, http.MethodPost, path, nil, g2Sign(t, a.f, http.MethodPost, path, nil, a.key, "", nil))
	return code, string(raw)
}

// seen is what the app learns when it asks whether the owner has allowed it, and what the owner's list says.
func (a appOf) seen(t *testing.T, owner *ecdsa.PrivateKey) (app bool, listed []bool) {
	t.Helper()
	path := "/api/grants/" + a.f.addr + "/" + a.addr
	code, raw := g2Call(t, a.f, http.MethodGet, path, nil, g2Sign(t, a.f, http.MethodGet, path, nil, a.key, "", nil))
	if code != http.StatusOK && code != http.StatusNotFound {
		t.Fatalf("the app's question: %d %s", code, raw)
	}
	all, list := g2Call(t, a.f, http.MethodGet, "/api/grants", nil, g2Sign(t, a.f, http.MethodGet, "/api/grants", nil, owner, "", nil))
	var parsed struct {
		Grants []struct {
			Grantee string `json:"grantee"`
			InForce *bool  `json:"in_force"`
		} `json:"grants"`
	}
	if err := json.Unmarshal(list, &parsed); all != http.StatusOK || err != nil {
		t.Fatalf("the owner's list: %d %s", all, list)
	}
	for _, g := range parsed.Grants {
		if g.Grantee != a.addr || g.InForce == nil {
			t.Fatalf("the owner's list: %s", list)
		}
		listed = append(listed, *g.InForce)
	}
	return code == http.StatusOK, listed
}

// The wallet of f.key is a company's key, or its user's own when the key is revoked. An app may order for it.
func appFixture(t *testing.T) (*userFixture, *walletUsers, appOf) {
	t.Helper()
	f, appKey, appAddr := g2GranteeFixture(t)
	w := &walletUsers{stubAccount: f.accounts, users: map[string]Key{f.addr: userOf("acc-w", f.addr, 20_000_000)}}
	f.accounts.verdicts["acc-w/pr-acc-w/"+WalletKeyID("acc-w", f.addr)] = *w.users[f.addr].Verdict
	f.br.Accounts = w
	return f, w, appOf{f, appKey, appAddr}
}

func TestAPermissionIsForWhoPaidWhenItWasGiven(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(f *userFixture, w *walletUsers)
		change func(f *userFixture, w *walletUsers)
		payer  string // from then on
	}{
		{"the company's key is revoked", func(*userFixture, *walletUsers) {},
			func(f *userFixture, w *walletUsers) { setRevoked(f, f.addr, true) }, "acc-w"},
		{"the key is revoked, the account stays", func(f *userFixture, w *walletUsers) { w.users[f.addr] = userOf("acc-1", f.addr, 20_000_000) },
			func(f *userFixture, w *walletUsers) { setRevoked(f, f.addr, true) }, "acc-1"},
		{"the wallet has another user", func(f *userFixture, w *walletUsers) { delete(f.accounts.keys, f.addr) },
			func(f *userFixture, w *walletUsers) { w.users[f.addr] = userOf("acc-next", f.addr, 20_000_000) }, "acc-next"},
		{"the wallet becomes a company's key", func(f *userFixture, w *walletUsers) { delete(f.accounts.keys, f.addr) },
			func(f *userFixture, w *walletUsers) { registerKey(f, f.addr, "acc-co", "pr-member", "key-member") }, "acc-co"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, app := appFixture(t)
			tc.before(f, w)
			app.allow(t, f.key)
			if code, _, raw := app.create(t); code != http.StatusOK {
				t.Fatalf("the app's create: %d %s", code, raw)
			}
			if known, listed := app.seen(t, f.key); !known || !slices.Equal(listed, []bool{true}) {
				t.Fatalf("in force: the app sees %v, the owner %v", known, listed)
			}
			tc.change(f, w)
			ordered := func() int {
				orders, err := f.store.ListOrdersByAccount(context.Background(), tc.payer)
				if err != nil {
					t.Fatal(err)
				}
				return len(orders)
			}
			had := ordered()
			code, _, raw := app.create(t)
			if code != http.StatusForbidden || codeOf([]byte(raw)) != "no_grant" || ordered() != had {
				t.Fatalf("the app's create at the cost of somebody who allowed nothing: %d %s, %d orders more", code, raw, ordered()-had)
			}
			ask := "/v1/account?on_behalf_of=" + f.addr
			if code, raw := g2Call(t, f, http.MethodGet, ask, nil, g2Sign(t, f, http.MethodGet, ask, nil, app.key, "", nil)); code != http.StatusForbidden || codeOf(raw) != "no_grant" {
				t.Fatalf("the app asks for the account of somebody who allowed nothing: %d %s", code, raw)
			}
			if known, listed := app.seen(t, f.key); known || !slices.Equal(listed, []bool{false}) {
				t.Fatalf("not in force: the app sees %v, the owner %v", known, listed)
			}
			app.allow(t, f.key)
			if code, _, raw := app.create(t); code != http.StatusOK || ordered() != had+1 {
				t.Fatalf("after the owner allowed it again: %d %s, %d orders more", code, raw, ordered()-had)
			}
		})
	}
}

func TestAPermissionFromBeforeTheWalletsIsForRegisteredKeys(t *testing.T) {
	f, _, app := appFixture(t)
	app.allow(t, f.key)
	if _, err := f.store.db.Exec(`UPDATE grants SET key_id=''`); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := app.create(t); code != http.StatusOK {
		t.Fatalf("while the key pays: %d %s", code, raw)
	}
	setRevoked(f, f.addr, true)
	if code, _, raw := app.create(t); code != http.StatusForbidden || codeOf([]byte(raw)) != "no_grant" {
		t.Fatalf("when the wallet's user would pay: %d %s", code, raw)
	}
}

// A permission is looked at once more where the order is written: who pays may have changed since the request came in.
func TestThePermissionIsCheckedAgainWithItsKey(t *testing.T) {
	f, _, app := appFixture(t)
	app.allow(t, f.key)
	_, id, _ := app.create(t)
	order := orderOf(t, f, "acc-1", id)
	other := WalletKeyID("acc-w", f.addr)
	ctx, now := context.Background(), f.br.Now().Unix()
	payer := TripleVerdict{AccountID: order.AccountID, PrincipalID: order.PrincipalID, KeyID: other, Serve: true, RefreshedAt: now, WrittenAt: now}
	if _, err := f.store.StartOrder(ctx, order.ID, payer, KeyState{KeyID: other, Usable: true, BegunAt: now, WrittenAt: now}, f.addr, other, 0, now); !errors.Is(err, ErrNoGrant) {
		t.Fatalf("a start for another payer than the permission is for: %v", err)
	}
	next := *order
	next.ID, next.SandboxID, next.KeyID, next.State = "order-of-another-payer", "", other, OrderPlacing
	if err := f.store.PlaceOrder(ctx, &next, now+60, now, nil, nil, KeyState{KeyID: other, Usable: true, BegunAt: now, WrittenAt: now}); !errors.Is(err, ErrNoGrant) {
		t.Fatalf("an order for another payer than the permission is for: %v", err)
	}
}

func TestWithoutAnAnswerAPermissionIsShownAsItStands(t *testing.T) {
	f, w, app := appFixture(t)
	app.allow(t, f.key)
	nothingAnswers(f, w)
	if known, listed := app.seen(t, f.key); !known || !slices.Equal(listed, []bool{true}) {
		t.Fatalf("while nothing answers: the app sees %v, the owner %v", known, listed)
	}
}

// Somebody pays for a sandbox from their own account and adds the wallet to a company's account later. The sandbox
// stays with who pays for it, and the wallet that ordered it can still see it, enter it, stop it, start it and end it.
func TestAWalletKeepsWhatItOrderedWhenItBecomesAKey(t *testing.T) {
	become := func(t *testing.T) (*userFixture, *walletUsers, *d11Caller, *clockBox, *Order) {
		f, w, c, wall := walletFixture(t)
		own := c.mustCreate(t, "acc-w")
		registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
		passes(t, f, wall, 11*time.Minute, 2)
		if v := d1UsageVerdict(t, f, own, wall.Now()); v != "continue" {
			t.Fatalf("it is told to %s", v)
		}
		return f, w, c, wall, own
	}
	// listed is each sandbox of the wallet's list with the account it names.
	listed := func(t *testing.T, c *d11Caller) map[string]string {
		t.Helper()
		code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil)
		var rows []struct {
			ID        string `json:"id"`
			AccountID string `json:"account_id"`
		}
		if err := json.Unmarshal(raw, &rows); code != http.StatusOK || err != nil {
			t.Fatalf("the list: %d %s", code, raw)
		}
		out := map[string]string{}
		for _, row := range rows {
			out[row.ID] = row.AccountID
		}
		return out
	}
	t.Run("everything it can do", func(t *testing.T) {
		f, _, c, _, own := become(t)
		company := c.mustCreate(t, "acc-co")
		if got := listed(t, c); len(got) != 2 || got[own.SandboxID] != "acc-w" || got[company.SandboxID] != "" {
			t.Fatalf("the list: %v", got)
		}
		path := "/api/sandbox/" + own.SandboxID
		for _, r := range [][2]string{{http.MethodGet, path}, {http.MethodPost, path + "/ssh-access"}, {http.MethodPost, "/api/toolbox/" + own.SandboxID + "/toolbox/process/execute"},
			{http.MethodPost, path + "/stop"}, {http.MethodPost, path + "/start"}} {
			if code, raw := c.do(t, r[0], r[1], nil); code != http.StatusOK && code != 218 { // the provider's own answer in the sandbox
				t.Fatalf("%s %s: %d %s", r[0], r[1], code, raw)
			}
		}
		if o := orderOf(t, f, "acc-w", own.SandboxID); o.KeyID != WalletKeyID("acc-w", c.addr) || o.State != OrderOpen {
			t.Fatalf("started again it is paid by %s", o.KeyID)
		}
		if code, raw := c.do(t, http.MethodDelete, path, nil); code != http.StatusOK && code != http.StatusAccepted {
			t.Fatalf("its delete: %d %s", code, raw)
		}
		if got := listed(t, c); len(got) != 1 {
			t.Fatalf("the list after its delete: %v", got)
		}
	})
	t.Run("not when the wallet has another user by now", func(t *testing.T) {
		_, w, c, _, own := become(t)
		w.users[c.addr] = userOf("acc-next", c.addr, 20_000_000)
		if got := listed(t, c); len(got) != 0 {
			t.Fatalf("the list: %v", got)
		}
		for _, r := range everyRequestAbout(own.SandboxID)[1:] {
			if code, raw := c.do(t, r[0], r[1], nil); code != http.StatusNotFound {
				t.Errorf("%s %s: %d %s", r[0], r[1], code, raw)
			}
		}
	})
	t.Run("not when nobody signed in with it at the last reading", func(t *testing.T) {
		f, w, c, wall, own := become(t)
		delete(w.users, c.addr)
		passes(t, f, wall, 11*time.Minute, 1)
		w.err = errors.New("503")
		if got := listed(t, c); len(got) != 0 {
			t.Fatalf("the list: %v", got)
		}
		if code, raw := c.do(t, http.MethodPost, "/api/sandbox/"+own.SandboxID+"/stop", nil); code != http.StatusServiceUnavailable {
			t.Fatalf("its stop: %d %s", code, raw)
		}
	})
	t.Run("while the wallet cannot be asked about", func(t *testing.T) {
		_, w, c, wall, own := become(t)
		w.err = errors.New("503")
		if got := listed(t, c); got[own.SandboxID] != "acc-w" {
			t.Fatalf("the list: %v", got)
		}
		path := "/api/sandbox/" + own.SandboxID
		if code, raw := c.do(t, http.MethodPost, path+"/stop", nil); code != http.StatusOK {
			t.Fatalf("its stop: %d %s", code, raw)
		}
		if code, raw := c.do(t, http.MethodPost, path+"/start", nil); code != http.StatusServiceUnavailable || codeOf(raw) != "account_unavailable" {
			t.Fatalf("a start needs a fresh answer: %d %s", code, raw)
		}
		wall.advance(25 * time.Hour)
		if code, raw := c.do(t, http.MethodPost, path+"/stop", nil); code != http.StatusServiceUnavailable {
			t.Fatalf("a day later the last answer holds no longer: %d %s", code, raw)
		}
		if got := listed(t, c); len(got) != 0 {
			t.Fatalf("the list a day later: %v", got)
		}
	})
	t.Run("somebody else's sandbox stays somebody else's", func(t *testing.T) {
		f, w, c, _, _ := become(t)
		stranger := anotherWallet(t, f)
		w.users[stranger.addr] = userOf("acc-s", stranger.addr, 20_000_000)
		f.accounts.verdicts["acc-s/pr-acc-s/"+WalletKeyID("acc-s", stranger.addr)] = *w.users[stranger.addr].Verdict
		theirs := stranger.mustCreate(t, "acc-s")
		for _, r := range everyRequestAbout(theirs.SandboxID)[1:] {
			if code, raw := c.do(t, r[0], r[1], nil); code != http.StatusNotFound {
				t.Errorf("%s %s: %d %s", r[0], r[1], code, raw)
			}
		}
	})
}

func TestAnAppStartsWhatItOrderedForTheSamePayer(t *testing.T) {
	setUp := func(t *testing.T) (*userFixture, *walletUsers, appOf, string) {
		f, w, app := appFixture(t)
		delete(f.accounts.keys, f.addr)
		app.allow(t, f.key)
		code, id, raw := app.create(t)
		if code != http.StatusOK {
			t.Fatalf("the app's create: %d %s", code, raw)
		}
		return f, w, app, id
	}
	t.Run("the wallet is a company's key by now", func(t *testing.T) {
		f, w, app, id := setUp(t)
		registerKey(f, f.addr, "acc-co", "pr-member", "key-member")
		if code, raw := app.start(t, id); code != http.StatusOK {
			t.Fatalf("the app's start: %d %s", code, raw)
		}
		if o := orderOf(t, f, "acc-w", id); o.KeyID != WalletKeyID("acc-w", f.addr) {
			t.Fatalf("it is paid by %s", o.KeyID)
		}
		w.err = errors.New("503")
		if code, raw := app.start(t, id); code != http.StatusServiceUnavailable || codeOf([]byte(raw)) != "account_unavailable" {
			t.Fatalf("the app's start while the wallet cannot be asked about: %d %s", code, raw)
		}
	})
	// The permission in force is then for the key. The same person signed it, and only this app may start the sandbox.
	t.Run("and the app was allowed again since", func(t *testing.T) {
		f, w, app, id := setUp(t)
		registerKey(f, f.addr, "acc-co", "pr-member", "key-member")
		app.allow(t, f.key)
		if code, raw := app.start(t, id); code != http.StatusOK {
			t.Fatalf("the app's start: %d %s", code, raw)
		}
		if o := orderOf(t, f, "acc-w", id); o.KeyID != WalletKeyID("acc-w", f.addr) {
			t.Fatalf("it is paid by %s", o.KeyID)
		}
		setRevoked(f, f.addr, true)
		if code, raw := app.start(t, id); code != http.StatusForbidden || codeOf([]byte(raw)) != "no_grant" {
			t.Fatalf("the app's start once the key it was allowed for is revoked: %d %s", code, raw)
		}
		app.allow(t, f.key)
		if code, raw := app.start(t, id); code != http.StatusOK {
			t.Fatalf("the app's start with the next permission: %d %s", code, raw)
		}
		w.users[f.addr] = userOf("acc-next", f.addr, 20_000_000)
		app.allow(t, f.key)
		if code, raw := app.start(t, id); code != http.StatusForbidden || codeOf([]byte(raw)) != "payer_moved" {
			t.Fatalf("the app's start for the wallet's next user: %d %s", code, raw)
		}
	})
	t.Run("the wallet has another user", func(t *testing.T) {
		f, w, app, id := setUp(t)
		w.users[f.addr] = userOf("acc-next", f.addr, 20_000_000)
		if code, raw := app.start(t, id); code != http.StatusForbidden || codeOf([]byte(raw)) != "payer_moved" {
			t.Fatalf("the app's start: %d %s", code, raw)
		}
	})
	t.Run("nobody signs in with it and it is a key", func(t *testing.T) {
		f, w, app, id := setUp(t)
		delete(w.users, f.addr)
		registerKey(f, f.addr, "acc-co", "pr-member", "key-member")
		if code, raw := app.start(t, id); code != http.StatusForbidden || codeOf([]byte(raw)) != "payer_moved" {
			t.Fatalf("the app's start: %d %s", code, raw)
		}
	})
}

type recordedUsage struct {
	*walletUsers
	items []UsageItemReport
}

func (r *recordedUsage) ReportUsage(ctx context.Context, items []UsageItemReport) ([]ItemOutcome, []Verdict, error) {
	r.items = append(r.items, items...)
	return r.walletUsers.ReportUsage(ctx, items)
}

func TestEveryMinuteIsChargedToWhoPaidThen(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	reported := &recordedUsage{walletUsers: w}
	f.br.Accounts = reported
	registerKey(f, c.addr, "acc-w", "pr-acc-w", "key-w")
	order := c.mustCreate(t, "acc-w")
	wallet := WalletKeyID("acc-w", c.addr)
	var want, got []string
	minute := func(id string) {
		t.Helper()
		wall.advance(time.Minute)
		if v := d1UsageVerdict(t, f, orderOf(t, f, "acc-w", order.SandboxID), wall.Now()); v != "continue" {
			t.Fatalf("a minute of %s: %s", id, v)
		}
		want = append(want, id)
	}
	startAs := func(revoked bool, id string) {
		t.Helper()
		setRevoked(f, c.addr, revoked)
		if code, raw := c.do(t, http.MethodPost, "/api/sandbox/"+order.SandboxID+"/start", nil); code != http.StatusOK {
			t.Fatalf("the start: %d %s", code, raw)
		}
		if o := orderOf(t, f, "acc-w", order.SandboxID); o.KeyID != id || o.KeyAddress != c.addr {
			t.Fatalf("the order is paid by %s of %s", o.KeyID, o.KeyAddress)
		}
	}
	minute("key-w")
	startAs(true, wallet)
	minute(wallet)
	startAs(false, "key-w")
	minute("key-w")
	if err := f.br.DrainOutbox(context.Background(), 1000); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(reported.items, func(a, b UsageItemReport) int { return int(a.WindowStart - b.WindowStart) })
	minutes := map[int64]bool{}
	for _, it := range reported.items {
		if it.AccountID != "acc-w" || it.PrincipalID != "pr-acc-w" {
			t.Errorf("an item of %s %s", it.AccountID, it.PrincipalID)
		}
		if !minutes[it.WindowStart] {
			minutes[it.WindowStart] = true
			got = append(got, it.KeyID)
		} else if got[len(got)-1] != it.KeyID {
			t.Errorf("one minute is charged to %s and to %s", got[len(got)-1], it.KeyID)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the minutes were charged to %v, want %v", got, want)
	}
}
