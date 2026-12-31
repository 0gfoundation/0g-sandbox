package acctbroker

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Whoever hears who signs in with a wallet tells everybody: from that answer on nothing goes by an older one, whichever
// question brought it, whatever failed on the way, and after a restart. In these tests the account service answers
// nothing after the one answer that counts.

// walletWrites counts the writes about who signs in with a wallet, and fails as many as it is told to.
type walletWrites struct {
	*SQLiteStore
	mu          sync.Mutex
	fails, done int
}

func (s *walletWrites) fail(times int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fails = times
}

// counted is how many are to fail yet, and how many were let through.
func (s *walletWrites) counted() (fails, done int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fails, s.done
}

func (s *walletWrites) StoreWalletUser(ctx context.Context, address string, user LastKey, cursor, now int64) error {
	s.mu.Lock()
	fails := s.fails > 0
	if fails {
		s.fails--
	} else {
		s.done++
	}
	s.mu.Unlock()
	if fails {
		return errors.New("database is locked")
	}
	return s.SQLiteStore.StoreWalletUser(ctx, address, user, cursor, now)
}

// leavesWhenAnswered ends the request as soon as the answer about its wallet has come in.
type leavesWhenAnswered struct {
	*walletUsers
	leave context.CancelFunc
}

func (l *leavesWhenAnswered) LookupWallet(ctx context.Context, address string) (Key, error) {
	defer l.leave()
	return l.walletUsers.LookupWallet(ctx, address)
}

type unread struct{ header http.Header }

func (u unread) Header() http.Header         { return u.header }
func (u unread) Write(p []byte) (int, error) { return len(p), nil }
func (u unread) WriteHeader(int)             {}

// reached names the requests that got at a sandbox.
func reached(do func(method, path string) (int, []byte), sandbox string) (got []string) {
	for _, r := range append(everyRequestAbout(sandbox), [2]string{http.MethodPost, "/api/toolbox/" + sandbox + "/toolbox/process/execute"}) {
		if code, raw := do(r[0], r[1]); strings.Contains(string(raw), sandbox) || r[1] != "/api/sandbox" && code < 300 {
			got = append(got, r[0]+" "+r[1])
		}
	}
	return got
}

func nextSignsIn(w *walletUsers, address string) {
	w.users[address] = userOf("acc-next", address, 20_000_000)
}

func nobodySignsIn(w *walletUsers, address string) { delete(w.users, address) }

// heardIn is a wallet whose user has a sandbox that it ordered, one that an app ordered for it, and one of another wallet.
type heardIn struct {
	*testing.T
	f                *userFixture
	w                *walletUsers
	c                *d11Caller
	app              appOf
	wall             *clockBox
	own, apps, other string
}

func newHeardIn(t *testing.T) *heardIn {
	f, w, app := appFixture(t)
	h := &heardIn{T: t, f: f, w: w, c: &d11Caller{f: f, key: f.key, addr: f.addr}, app: app, wall: &clockBox{t: time.Unix(1800000000, 0)}}
	f.br.Now = h.wall.Now
	delete(f.accounts.keys, f.addr)
	app.allow(t, f.key)
	code, sandbox, raw := app.create(t)
	if code != http.StatusOK {
		t.Fatalf("the app's create: %d %s", code, raw)
	}
	second := anotherWallet(t, f)
	w.users[second.addr] = userOf("acc-w", second.addr, 20_000_000)
	h.own, h.apps, h.other = h.c.mustCreate(t, "acc-w").SandboxID, sandbox, second.mustCreate(t, "acc-w").SandboxID
	return h
}

func (h *heardIn) list() { h.c.do(h.T, http.MethodGet, "/api/sandbox", nil) }
func (h *heardIn) pass() { passes(h.T, h.f, h.wall, 6*time.Minute, 1) }

func (h *heardIn) listAndLeave() {
	ctx, leave := context.WithCancel(context.Background())
	h.f.br.Accounts = &leavesWhenAnswered{h.w, leave}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://broker/api/sandbox", nil)
	for name, value := range h.f.signUserReq(h.T, http.MethodGet, "/api/sandbox", nil, h.c.key) {
		req.Header.Set(name, value)
	}
	h.f.br.Handler().ServeHTTP(unread{http.Header{}}, req)
	h.f.br.Accounts = h.w
}

func (h *heardIn) appStarts() {
	if code, raw := h.app.start(h.T, h.apps); code != http.StatusForbidden {
		h.Fatalf("the app's start: %d %s", code, raw)
	}
}

func TestWhoeverHearsOfTheNextUserTellsEverybody(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hears func(h *heardIn)
		fails int
	}{
		{"a list", (*heardIn).list, 0},
		{"a list, and it cannot be written", (*heardIn).list, 1},
		{"a look at its sandbox, and it cannot be written", func(h *heardIn) {
			if code, raw := h.c.do(h.T, http.MethodGet, "/api/sandbox/"+h.own, nil); code != http.StatusInternalServerError {
				h.Errorf("the look: %d %s", code, raw)
			}
		}, 1},
		{"the pass", (*heardIn).pass, 0},
		{"the pass, and it cannot be written", (*heardIn).pass, 1},
		{"a list whose caller has left", (*heardIn).listAndLeave, 0},
		{"an app's start", (*heardIn).appStarts, 0},
		{"an app's start, and it cannot be written", func(h *heardIn) {
			if code, raw := h.app.start(h.T, h.apps); code != http.StatusInternalServerError {
				h.Errorf("the app's start: %d %s", code, raw)
			}
		}, 1},
	} {
		for _, now := range []struct {
			name string
			to   func(*walletUsers, string)
		}{{"another signs in", nextSignsIn}, {"nobody signs in", nobodySignsIn}} {
			for _, byNow := range []string{"", ", a key by now"} {
				t.Run(tc.name+", "+now.name+byNow, func(t *testing.T) {
					h := newHeardIn(t)
					f, c := h.f, h.c
					if byNow != "" {
						registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
					}
					if !lists(t, c, h.own) {
						t.Fatal("its user does not see it")
					}
					h.wall.advance(time.Minute)
					now.to(h.w, c.addr)
					writes := &walletWrites{SQLiteStore: f.store, fails: tc.fails}
					f.br.Store = writes
					tc.hears(h)
					if fails, _ := writes.counted(); fails > 0 {
						t.Fatal("nothing was to be written")
					}
					nothingAnswers(f, h.w)
					do := func(method, path string) (int, []byte) { return c.do(t, method, path, nil) }
					for _, when := range []string{"at once", "after a restart"} {
						for _, id := range []string{h.own, h.apps, h.other} {
							if got := reached(do, id); len(got) > 0 {
								t.Errorf("%s the wallet's next holder reached a sandbox of the former user's: %v", when, got)
							}
						}
						f.br.RefreshOpenOrderTriples(context.Background()) // writes what the database has not taken
						for _, id := range []string{h.own, h.apps} {
							if v := d1UsageVerdict(t, f, orderOf(t, f, "acc-w", id), h.wall.Now()); v != "stop" {
								t.Errorf("%s the former user's sandbox is told to %s", when, v)
							}
						}
						f.br = restarted(f)
					}
				})
			}
		}
	}
}

func TestWhoSignsInIsWrittenOnceInTenMinutes(t *testing.T) {
	f, _, c, wall := walletFixture(t)
	counts := &walletWrites{SQLiteStore: f.store}
	f.br.Store = counts
	for _, now := range []struct {
		after  time.Duration
		writes int
	}{{0, 1}, {time.Minute, 1}, {8 * time.Minute, 1}, {time.Minute, 2}, {time.Minute, 2}} {
		wall.advance(now.after)
		c.do(t, http.MethodGet, "/api/sandbox", nil)
		if _, done := counts.counted(); done != now.writes {
			t.Errorf("after %s more it is written %d times, want %d", now.after, done, now.writes)
		}
	}
}

// The pass reads a wallet every five minutes, not every time, so it writes what it hears also when nothing is new.
func TestThePassReadsAWalletEveryFiveMinutes(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	c.mustCreate(t, "acc-w")
	for _, now := range []struct {
		after time.Duration
		asks  int64
	}{{time.Minute, 0}, {5 * time.Minute, 1}, {time.Minute, 0}, {5 * time.Minute, 1}, {time.Minute, 0}} {
		asked := w.asked.Load()
		if passes(t, f, wall, now.after, 1); w.asked.Load()-asked != now.asks {
			t.Errorf("%s later the pass asked %d times, want %d", now.after, w.asked.Load()-asked, now.asks)
		}
	}
}

// The feed names a payer to have it read again. That is done with an answer to a question asked since.
func TestAnAnswerAboutAWalletLiftsAMarkFromBeforeItsQuestion(t *testing.T) {
	ctx := context.Background()
	f, _, c, _ := walletFixture(t)
	order := c.mustCreate(t, "acc-w")
	for _, asked := range []int64{4_000_000_099, 4_000_000_100} {
		if _, err := f.store.exec(ctx, `UPDATE key_states SET marked_at=4000000100 WHERE key_id=?`, order.KeyID); err != nil {
			t.Fatal(err)
		}
		user := LastKey{Address: walletRow(c.addr), AccountID: "acc-w", PrincipalID: order.PrincipalID, KeyID: order.KeyID, Usable: true, AskedAt: asked}
		if err := f.store.StoreWalletUser(ctx, c.addr, user, 0, 4_000_000_101); err != nil {
			t.Fatal(err)
		}
		state, _, err := f.store.StoredKeyState(ctx, order.KeyID)
		if lifted := state.MarkedAt == 0; err != nil || lifted != (asked == 4_000_000_100) || !state.Usable {
			t.Errorf("asked at %d: %+v %v", asked, state, err)
		}
	}
}

// Who signs in with a wallet says nothing about the key at its address: what was ordered with that goes on.
func TestWhoSignsInSaysNothingOfTheKey(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	own := c.mustCreate(t, "acc-w")
	registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
	theirs := c.mustCreate(t, "acc-co")
	for _, want := range []string{"continue", "stop"} {
		wall.advance(time.Minute)
		c.do(t, http.MethodGet, "/api/sandbox", nil)
		if v := d1UsageVerdict(t, f, own, wall.Now()); v != want {
			t.Errorf("its user's own sandbox is told to %s, want %s", v, want)
		}
		if v := d1UsageVerdict(t, f, theirs, wall.Now()); v != "continue" {
			t.Errorf("the company's sandbox is told to %s", v)
		}
		nobodySignsIn(w, c.addr)
	}
}

// The wallet has served two users: the first has a sandbox open that it ordered, the second has one that another wallet
// of theirs ordered. The pass asks for the sake of the first, and what it hears holds for both.
func TestThePassTellsOfEveryUserOfTheWallet(t *testing.T) {
	first := func(w *walletUsers, address string) { w.users[address] = userOf("acc-w", address, 20_000_000) }
	for name, now := range map[string]func(*walletUsers, string){"nobody": nobodySignsIn, "the first again": first, "a third": nextSignsIn} {
		t.Run(name, func(t *testing.T) {
			f, w, c, wall := walletFixture(t)
			c.mustCreate(t, "acc-w")
			other := anotherWallet(t, f)
			w.users[other.addr], w.users[c.addr] = userOf("acc-second", other.addr, 20_000_000), userOf("acc-second", c.addr, 20_000_000)
			theirs := other.mustCreate(t, "acc-second")
			if !lists(t, c, theirs.SandboxID) {
				t.Fatal("the second user does not see it")
			}
			now(w, c.addr)
			passes(t, f, wall, 6*time.Minute, 1)
			verdicts, err := f.store.TripleVerdicts(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, v := range verdicts {
				if v.PayerID != "" && v.PayerID != v.AccountID {
					t.Errorf("the money of %s goes by that of %s", v.AccountID, v.PayerID)
				}
			}
			nothingAnswers(f, w)
			do := func(method, path string) (int, []byte) { return c.do(t, method, path, nil) }
			if got := reached(do, theirs.SandboxID); len(got) > 0 {
				t.Errorf("whoever signs with the wallet reached the second user's sandbox: %v", got)
			}
		})
	}
}

// What was heard while an order was on its way counts for that order as well: while the provider makes the sandbox, and
// before anything is written about it.
func TestAnOrderOnItsWayIsNotPlacedForAFormerUser(t *testing.T) {
	t.Run("at the provider", func(t *testing.T) {
		f, w, c, wall := walletFixture(t)
		gate, made := make(chan struct{}), make(chan string)
		f.prov1.createGate.Store(gate)
		go func() {
			_, id, _ := c.create(t)
			made <- id
		}()
		for f.prov1.creates.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		wall.advance(2 * time.Second)
		nextSignsIn(w, c.addr)
		c.do(t, http.MethodGet, "/api/sandbox", nil)
		close(gate)
		id := <-made
		wall.advance(58 * time.Second)
		if v := d1UsageVerdict(t, f, orderOf(t, f, "acc-w", id), wall.Now()); v != "stop" {
			t.Errorf("the former user's sandbox is told to %s", v)
		}
	})
	t.Run("before it is written", func(t *testing.T) {
		f, w, c, _ := walletFixture(t)
		body := createBody(f, nil)
		req, _ := http.NewRequest(http.MethodPost, "http://broker/api/sandbox", &firstRead{Reader: bytes.NewReader(body), then: func() {
			nextSignsIn(w, c.addr)
			c.do(t, http.MethodGet, "/api/sandbox", nil)
		}})
		for name, value := range f.signUserReq(t, http.MethodPost, "/api/sandbox", body, c.key) {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		f.br.Handler().ServeHTTP(rec, req)
		if orders, err := f.store.ListOrdersByAccount(context.Background(), "acc-w", OrderOpen); err != nil || len(orders) > 0 || rec.Code == http.StatusOK {
			t.Errorf("a former user pays for %d sandboxes: %d %s %v", len(orders), rec.Code, rec.Body, err)
		}
	})
}

// firstRead does something when the body of a request is read, which is after its payer was asked for.
type firstRead struct {
	io.Reader
	then func()
}

func (r *firstRead) Read(p []byte) (int, error) {
	if then := r.then; then != nil {
		r.then = nil
		then()
	}
	return r.Reader.Read(p)
}

// Whoever still signs in with the wallet has their sandboxes when nothing answers, whatever has been in between.
func TestTheUserOfAWalletIsNotShutOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(t *testing.T, f *userFixture, w *walletUsers, c *d11Caller, wall *clockBox)
	}{
		{"the pass has read them", func(t *testing.T, f *userFixture, _ *walletUsers, _ *d11Caller, wall *clockBox) {}},
		{"a company's key at the address was revoked", func(t *testing.T, f *userFixture, _ *walletUsers, c *d11Caller, wall *clockBox) {
			registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
			c.mustCreate(t, "acc-co")
			passes(t, f, wall, 6*time.Minute, 1)
			setRevoked(f, c.addr, true)
		}},
		{"nobody signed in with it for a while", func(t *testing.T, f *userFixture, w *walletUsers, c *d11Caller, wall *clockBox) {
			user := w.users[c.addr]
			delete(w.users, c.addr)
			passes(t, f, wall, 6*time.Minute, 2)
			w.users[c.addr] = user
		}},
		{"they came back while a key pays, and a list has shown it", func(t *testing.T, f *userFixture, w *walletUsers, c *d11Caller, wall *clockBox) {
			user := w.users[c.addr]
			registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
			delete(w.users, c.addr)
			c.do(t, http.MethodGet, "/api/sandbox", nil)
			w.users[c.addr] = user
			c.do(t, http.MethodGet, "/api/sandbox", nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, wall := walletFixture(t)
			own := c.mustCreate(t, "acc-w")
			tc.before(t, f, w, c, wall)
			if !strings.Contains(tc.name, "a list") {
				passes(t, f, wall, 6*time.Minute, 3)
			}
			if wall.advance(time.Minute); d1UsageVerdict(t, f, own, wall.Now()) != "continue" {
				t.Error("their sandbox is stopped")
			}
			nothingAnswers(f, w)
			wall.advance(time.Hour)
			for _, r := range everyRequestAbout(own.SandboxID) {
				if code, raw := c.do(t, r[0], r[1], nil); code != http.StatusOK && code != http.StatusAccepted {
					t.Errorf("%s %s: %d %.120s", r[0], r[1], code, raw)
				}
			}
		})
	}
}

// Of a sandbox that nobody has, a wallet that is a key by now hears the same whether a former user of it has one or not.
func TestAnUnknownSandboxIsAnsweredWithoutAQuestion(t *testing.T) {
	f, w, c, _ := walletFixture(t)
	c.mustCreate(t, "acc-w")
	nextSignsIn(w, c.addr)
	registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
	w.err = errors.New("no answer")
	asked := w.asked.Load()
	code, raw := c.do(t, http.MethodGet, "/api/sandbox/sbx-none", nil)
	if code != http.StatusNotFound || w.asked.Load() != asked {
		t.Errorf("%d %s after %d questions", code, raw, w.asked.Load()-asked)
	}
}

func TestADeleteAskedAgainIsAnsweredTheSame(t *testing.T) {
	for _, asKey := range []bool{false, true} {
		f, _, c, _ := walletFixture(t)
		own := c.mustCreate(t, "acc-w")
		if asKey {
			registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
		}
		f.prov1.failMode = "delete_503"
		for i := range 2 {
			if code, raw := c.do(t, http.MethodDelete, "/api/sandbox/"+own.SandboxID, nil); code != http.StatusAccepted {
				t.Errorf("a key by now %v, delete %d: %d %s", asKey, i+1, code, raw)
			}
		}
	}
}

func TestEachQuestionHasItsOwnTime(t *testing.T) {
	old := lastKeyWaitLimit
	lastKeyWaitLimit = 300 * time.Millisecond
	defer func() { lastKeyWaitLimit = old }()
	f, w, c, _, order := companyFixture(t)
	setRevoked(f, c.addr, true)
	f.accounts.lookupHook = func(address string) (Key, error) {
		time.Sleep(200 * time.Millisecond)
		return f.accounts.keys[address], nil
	}
	f.br.Accounts = &lateWallets{w, 200 * time.Millisecond}
	if code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil); code != http.StatusOK || strings.Contains(string(raw), order.SandboxID) {
		t.Errorf("the wallet's own list: %d %s", code, raw)
	}
}

// oneEvent is a feed that says one thing once.
type oneEvent struct {
	*walletUsers
	events []AccountEvent
	err    error
}

func (o *oneEvent) Feed(context.Context, string) ([]AccountEvent, string, error) {
	events, err := o.events, o.err
	o.events, o.err = nil, nil
	return events, "7", err
}

// Nobody reads a key again that has no sandbox open. When the feed names it, its last answer is forgotten, and an answer
// that was on its way then is not kept, whatever the broker had heard of the address before.
func TestTheLastAnswerAboutAKeyEndsWhenTheFeedNamesIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		event  AccountEvent
		err    error
		counts bool
	}{
		{"the key", AccountEvent{Type: "key", KeyID: "key-member"}, nil, false},
		{"its principal", AccountEvent{Type: "principal", PrincipalID: "pr-member"}, nil, false},
		{"its account", AccountEvent{Type: "account", AccountID: "acc-co"}, nil, false},
		{"the feed has lost its place", AccountEvent{}, ErrFeedGone, false},
		{"another key", AccountEvent{Type: "key", KeyID: "key-boss"}, nil, true},
		{"a verdict", AccountEvent{Type: "verdict", AccountID: "acc-co"}, nil, true},
	} {
		for _, heard := range []string{"nothing is on its way", "an answer is on its way", "the first answer is", "one after nobody was is", "two are and the later one comes first", "a question comes after it"} {
			t.Run(tc.name+", "+heard, func(t *testing.T) {
				f, w, c, _, order := companyFixture(t)
				w.err = ErrWalletsNotAnswered
				feed := &oneEvent{walletUsers: w, events: []AccountEvent{tc.event}, err: tc.err}
				if tc.err != nil {
					feed.events = nil
				}
				f.br.Accounts = feed
				turn := func() {
					if err := f.br.PollFeed(context.Background()); err != nil {
						t.Fatal(err)
					}
					f.br.tidyLastKeys() // the pass may come in between
				}
				served := func() {
					if !lists(t, c, order.SandboxID) {
						t.Error("the request is not served by its own answer")
					}
				}
				key, counts := f.accounts.keys[c.addr], tc.counts
				switch heard {
				case "the first answer is":
					f.forgets(t, c.addr)
				case "one after nobody was is":
					delete(f.accounts.keys, c.addr)
					c.do(t, http.MethodGet, "/api/sandbox", nil)
					f.accounts.keys[c.addr] = key
				}
				switch heard {
				case "nothing is on its way":
					turn()
				case "a question comes after it":
					turn()
					served()
					counts = true
				default:
					last := func(string) (Key, error) {
						f.accounts.lookupHook = nil
						turn()
						return key, nil
					}
					f.accounts.lookupHook = last
					if heard == "two are and the later one comes first" {
						f.accounts.lookupHook = func(string) (Key, error) {
							f.accounts.lookupHook = last
							served()
							return key, nil
						}
					}
					served()
				}
				nothingAnswers(f, w)
				for range 2 { // the second time after a restart
					if code, raw := c.do(t, http.MethodGet, "/api/sandbox/"+order.SandboxID, nil); (code == http.StatusOK) != counts {
						t.Errorf("%d %.120s", code, raw)
					}
					f.br = restarted(f)
				}
			})
		}
	}
}

// failsOnce fails the next write, or the next reading, of the last answers. during is what happens in the middle of one.
type failsOnce struct {
	*SQLiteStore
	write, read bool
	during      func()
}

func (s *failsOnce) StoreLastKey(ctx context.Context, row LastKey) error {
	if s.write {
		s.write = false
		return errors.New("database is locked")
	}
	if during := s.during; during != nil {
		s.during = nil
		during()
	}
	return s.SQLiteStore.StoreLastKey(ctx, row)
}

func (s *failsOnce) AllLastKeys(ctx context.Context) (map[string]LastKey, error) {
	if s.read {
		s.read = false
		return nil, errors.New("database is locked")
	}
	return s.SQLiteStore.AllLastKeys(ctx)
}

// While the database does not take that a key was named, the feed's place stays, so that a broker which begins again
// hears of it again.
func TestTheFeedGoesOnOnlyWhenWhatItNamedIsForgotten(t *testing.T) {
	for name, fails := range map[string]failsOnce{"it cannot be written": {write: true}, "the answers cannot be read": {read: true}} {
		for _, begins := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, the broker begins again %v", name, begins), func(t *testing.T) {
				f, w, c, _, order := companyFixture(t)
				w.err = ErrWalletsNotAnswered
				said := []AccountEvent{{Type: "key", KeyID: "key-member"}}
				f.br = restarted(f)
				f.br.Store = &failsOnce{SQLiteStore: f.store, write: fails.write, read: fails.read}
				f.br.Accounts = &oneEvent{walletUsers: w, events: said}
				before := feedPlace(t, f.store)
				if err := f.br.PollFeed(context.Background()); err == nil || feedPlace(t, f.store) != before {
					t.Fatalf("the feed's place: %q, %v", feedPlace(t, f.store), err)
				}
				if begins {
					f.br = restarted(f)
				}
				f.br.Accounts = &oneEvent{walletUsers: w, events: said}
				if err := f.br.PollFeed(context.Background()); err != nil || feedPlace(t, f.store) != "7" {
					t.Fatalf("the next time: %q, %v", feedPlace(t, f.store), err)
				}
				f.br = restarted(f)
				nothingAnswers(f, w)
				if code, raw := c.do(t, http.MethodGet, "/api/sandbox/"+order.SandboxID, nil); code == http.StatusOK {
					t.Errorf("the old answer counts again: %s", raw)
				}
			})
		}
	}
}

// The feed names a key while the answer about it is on its way into the database.
func TestAnAnswerThatIsBeingWrittenIsForgottenToo(t *testing.T) {
	f, w, c, _, order := companyFixture(t)
	w.err = ErrWalletsNotAnswered
	f.forgets(t, c.addr)
	f.br.Accounts = &oneEvent{walletUsers: w, events: []AccountEvent{{Type: "key", KeyID: "key-member"}}}
	named := func() bool {
		f.br.lastKeysMu.Lock()
		defer f.br.lastKeysMu.Unlock()
		return len(f.br.lastKeysNamed) > 0
	}
	turn := make(chan error, 1)
	f.br.Store = &failsOnce{SQLiteStore: f.store, during: func() {
		go func() { turn <- f.br.PollFeed(context.Background()) }()
		for deadline := time.Now().Add(5 * time.Second); !named() && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
	}}
	if !lists(t, c, order.SandboxID) {
		t.Error("the request is not served by its own answer")
	}
	if err := <-turn; err != nil {
		t.Fatal(err)
	}
	nothingAnswers(f, w)
	for range 2 { // the second time after a restart
		if code, raw := c.do(t, http.MethodGet, "/api/sandbox/"+order.SandboxID, nil); code == http.StatusOK {
			t.Errorf("the old answer counts: %s", raw)
		}
		f.br = restarted(f)
	}
}

// A colleague starts what the wallet ordered, and the provider refuses. The sandbox goes back to who paid before only as
// far as that one may pay still: meanwhile another may have been heard to sign in with the wallet, or the feed may have
// named the key, which was nobody's payer just then.
func TestARefusedStartGivesNothingBackToWhoPaysNoLonger(t *testing.T) {
	for _, tc := range []struct {
		name       string
		registered bool
		before     func(w *walletUsers, address string)
		meanwhile  func(w *walletUsers, address string)
		stops      bool
	}{
		{"nothing happens", false, nil, nil, false},
		{"another signs in", false, nil, nextSignsIn, true},
		{"nobody signs in", false, nil, nobodySignsIn, true},
		{"another had signed in, and its user is back", false, nextSignsIn, func(w *walletUsers, address string) {
			w.users[address] = userOf("acc-w", address, 20_000_000)
		}, false},
		{"the feed names the key", true, nil, func(w *walletUsers, address string) {
			key := w.keys[address]
			key.Suspended = true
			w.keys[address] = key
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, wall := walletFixture(t)
			colleague := anotherWallet(t, f)
			if tc.registered {
				registerKey(f, c.addr, "acc-w", "pr-acc-w", "key-w")
				f.br.Accounts = &oneEvent{walletUsers: w, events: []AccountEvent{{Type: "key", KeyID: "key-w"}}}
			}
			w.users[colleague.addr] = userOf("acc-w", colleague.addr, 20_000_000)
			own := c.mustCreate(t, "acc-w")
			wall.advance(time.Minute)
			heard := func(change func(*walletUsers, string)) {
				if change != nil {
					change(w, c.addr)
				}
				if tc.registered {
					if err := f.br.PollFeed(context.Background()); err != nil {
						t.Error(err)
					}
				} else if code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil); code == http.StatusInternalServerError {
					t.Errorf("the list: %d %s", code, raw)
				}
				wall.advance(time.Minute)
			}
			if tc.before != nil {
				heard(tc.before)
			}
			refusedStart(t, f, colleague, own, func() { heard(tc.meanwhile) }, nil)
			if tc.registered {
				passes(t, f, wall, time.Minute, 1)
			}
			nothingAnswers(f, w)
			if v := d1UsageVerdict(t, f, own, wall.Now()); (v == "stop") != tc.stops {
				t.Errorf("the next report is told to %s", v)
			}
		})
	}
}

// What a call said about a key or a wallet is told only when it is kept: a list without the sandboxes of the wallet's
// user, a permission that counts, or a refusal would otherwise be taken back by the older word after a restart.
func TestAWordThatIsNotKeptIsNotTold(t *testing.T) {
	t.Run("the list and the account of a key", func(t *testing.T) {
		f, _, c, wall := walletFixture(t)
		own := c.mustCreate(t, "acc-w")
		registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
		if !lists(t, c, own.SandboxID) {
			t.Fatal("what its user ordered is not listed")
		}
		store := &walletWrites{SQLiteStore: f.store}
		f.br.Store = store
		for _, path := range []string{"/api/sandbox", "/v1/account"} {
			wall.advance(11 * time.Minute)
			store.fail(1)
			if code, raw := c.do(t, http.MethodGet, path, nil); code != http.StatusInternalServerError {
				t.Errorf("%s: %d %.200s", path, code, raw)
			}
			if code, raw := c.do(t, http.MethodGet, path, nil); code != http.StatusOK || !strings.Contains(string(raw), own.SandboxID) {
				t.Errorf("%s once it is kept: %d %.200s", path, code, raw)
			}
		}
	})
	t.Run("the permissions", func(t *testing.T) {
		f, w, app := appFixture(t)
		wall := &clockBox{t: time.Unix(1800000000, 0)}
		f.br.Now = wall.Now
		delete(f.accounts.keys, f.addr)
		app.allow(t, f.key)
		store := &walletWrites{SQLiteStore: f.store}
		f.br.Store = store
		nextSignsIn(w, f.addr)
		one := "/api/grants/" + f.addr + "/" + app.addr
		for _, ask := range []struct {
			path string
			key  *ecdsa.PrivateKey
			kept int
		}{{one, app.key, http.StatusNotFound}, {"/api/grants", f.key, http.StatusOK}} {
			store.fail(1)
			for _, want := range []int{http.StatusInternalServerError, ask.kept} {
				code, raw := g2Call(t, f, http.MethodGet, ask.path, nil, g2Sign(t, f, http.MethodGet, ask.path, nil, ask.key, "", nil))
				if code != want || strings.Contains(string(raw), `"in_force":true`) {
					t.Errorf("%s: %d %.200s, want %d", ask.path, code, raw, want)
				}
			}
			wall.advance(11 * time.Minute)
		}
	})
	t.Run("that a key may not be used", func(t *testing.T) {
		f, w, c, _, _ := companyFixture(t)
		nobodySignsIn(w, c.addr)
		f.br.Store = &failsOnce{SQLiteStore: f.store, write: true}
		setRevoked(f, c.addr, true)
		for _, want := range []int{http.StatusInternalServerError, http.StatusForbidden} {
			if code, raw := c.do(t, http.MethodGet, "/api/sandbox", nil); code != want {
				t.Errorf("%d %s, want %d", code, raw, want)
			}
		}
	})
	t.Run("that it may be used is told all the same", func(t *testing.T) {
		f, _, c, _, order := companyFixture(t)
		f.forgets(t, c.addr)
		f.br.Store = &failsOnce{SQLiteStore: f.store, write: true}
		if !lists(t, c, order.SandboxID) {
			t.Error("the list")
		}
	})
	t.Run("a sandbox stops all the same", func(t *testing.T) {
		f, w, c, wall, _ := companyFixture(t)
		own := c.mustCreate(t, "acc-co")
		nobodySignsIn(w, c.addr)
		f.br.Store = &failsOnce{SQLiteStore: f.store, write: true}
		setRevoked(f, c.addr, true)
		passes(t, f, wall, 6*time.Minute, 1)
		if v := d1UsageVerdict(t, f, own, wall.Now()); v != "stop" {
			t.Errorf("the next report is told to %s", v)
		}
	})
}

// An event about an account says nothing of who signs in with a wallet: nothing stops, though nobody can be asked then.
func TestTheFeedTakesNothingFromAWallet(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	own := c.mustCreate(t, "acc-w")
	f.br.Accounts = &oneEvent{walletUsers: w, events: []AccountEvent{{Type: "account", AccountID: "acc-w"}, {Type: "principal", PrincipalID: "pr-acc-w"}}}
	nothingAnswers(f, w)
	if err := f.br.PollFeed(context.Background()); err != nil {
		t.Logf("the payer that it names: %v", err)
	}
	if place, err := f.store.FeedCursor(context.Background()); err != nil || place != "7" {
		t.Fatalf("the events were not taken in: %q %v", place, err)
	}
	wall.advance(time.Minute)
	if v := d1UsageVerdict(t, f, own, wall.Now()); v != "continue" || !lists(t, c, own.SandboxID) {
		t.Errorf("its sandbox is told to %s, or its user does not see it", v)
	}
}

// The alert tells when the first sandbox stops. One that stands still already is not it.
func TestTheAlertLeavesOutWhatStandsStill(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	c.mustCreate(t, "acc-w")
	nobodySignsIn(w, c.addr)
	passes(t, f, wall, 6*time.Minute, 1)
	poor := anotherWallet(t, f)
	w.users[poor.addr] = userOf("acc-p", poor.addr, 20_000_000)
	spent := poor.mustCreate(t, "acc-p")
	if err := f.store.SetTripleVerdict(context.Background(), TripleVerdict{AccountID: "acc-p", PrincipalID: spent.PrincipalID, KeyID: spent.KeyID,
		Reason: "no_funds", RefreshedAt: wall.Now().Unix(), WrittenAt: wall.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	wall.advance(3 * time.Minute)
	other := anotherWallet(t, f)
	w.users[other.addr] = userOf("acc-o", other.addr, 20_000_000)
	runs := other.mustCreate(t, "acc-o")
	want := wall.Now().Unix() + 86400
	if id, at, ok := f.store.FirstStopOfOpenOrders(context.Background(), 86400); !ok || id != runs.ID || at != want {
		t.Errorf("%s at %d %v, want %s at %d", id, at, ok, runs.ID, want)
	}
}
