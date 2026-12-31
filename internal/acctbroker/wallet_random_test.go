package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// randomRuns gives a test its runs, eight at a time: WALLET_RUNS says how many instead, WALLET_FIRST with which to begin.
func randomRuns(t *testing.T, runs int, run func(t *testing.T, rng *rand.Rand)) {
	first := 1
	if n, err := strconv.Atoi(os.Getenv("WALLET_RUNS")); err == nil {
		runs = n
	}
	if n, err := strconv.Atoi(os.Getenv("WALLET_FIRST")); err == nil {
		first = n
	}
	for side := range 8 {
		t.Run(strconv.Itoa(side), func(t *testing.T) {
			t.Parallel()
			for seed := first + side; seed < first+runs && !t.Failed(); seed += 8 {
				t.Run(fmt.Sprintf("WALLET_FIRST=%d", seed), func(t *testing.T) { run(t, rand.New(rand.NewSource(int64(seed)))) })
			}
		})
	}
}

// listens writes down what the account service said last about a wallet, whoever asked.
type listens struct {
	*walletUsers
	mu                 sync.Mutex
	address, user, key string // the accounts of whoever signs in with it and of the key at its address, "" when nobody
	cursor             int64  // the place in the feed that comes with its answers
}

func (l *listens) LookupWallet(ctx context.Context, address string) (Key, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	user, err := l.walletUsers.LookupWallet(ctx, address)
	if address == l.address && (err == nil || errors.Is(err, ErrKeyUnknown)) {
		l.user = user.AccountID
	}
	user.Cursor = l.cursor
	return user, err
}

func (l *listens) LookupKey(ctx context.Context, address string) (Key, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key, err := l.walletUsers.LookupKey(ctx, address)
	if address == l.address && (err == nil || errors.Is(err, ErrKeyUnknown)) {
		if l.key = ""; keyUsableNow(key, 0) {
			l.key = key.AccountID
		}
	}
	key.Cursor = l.cursor
	return key, err
}

// Users of a wallet come and go, it becomes a key of a company and stops being one, orders are placed with it, for it and
// beside it, the account service goes away and comes back, a write fails, the broker begins again. Whoever signs with the
// wallet sees and reaches what is theirs by the last answer that anybody has heard, and nothing else, and what the wallet
// ordered for an earlier user stops.
func TestInWhicheverOrderAWalletHasWhatIsItsUsers(t *testing.T) {
	randomRuns(t, 64, func(t *testing.T, rng *rand.Rand) {
		f, w, app := appFixture(t)
		c := &d11Caller{f: f, key: f.key, addr: f.addr}
		wall := &clockBox{t: time.Unix(1800000000, 0)}
		f.br.Now = wall.Now
		delete(f.accounts.keys, c.addr)
		delete(w.users, c.addr)
		l := &listens{walletUsers: w, address: c.addr, cursor: rng.Int63n(2)}
		f.br.Accounts = l
		writes := &walletWrites{SQLiteStore: f.store}
		f.br.Store = writes
		users := []string{"acc-a", "acc-b", "acc-c"}
		for _, u := range users {
			beside := anotherWallet(t, f)
			w.users[beside.addr] = userOf(u, beside.addr, 20_000_000)
			f.accounts.verdicts[u+"/pr-"+u+"/"+WalletKeyID(u, c.addr)] = *userOf(u, c.addr, 20_000_000).Verdict
			beside.mustCreate(t, u)
		}
		var log []string
		note := func(format string, args ...any) { log = append(log, fmt.Sprintf(format, args...)) }
		wrong := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("%s\n!! %s\nheard last: %q signs in, the key is of %q", strings.Join(log, "\n"), fmt.Sprintf(format, args...), l.user, l.key)
		}
		down := false
		open := func() (all []Order) {
			for _, account := range append([]string{"acc-co"}, users...) {
				orders, err := f.store.ListOrdersByAccount(context.Background(), account, OrderOpen)
				if err != nil {
					t.Fatal(err)
				}
				all = append(all, orders...)
			}
			return all
		}
		theirs := func(o Order) bool {
			if l.key == "" {
				return o.AccountID == l.user
			}
			return o.AccountID == l.key || o.KeyID == WalletKeyID(l.user, c.addr)
		}
		shown := func(path string) (int, []string) {
			code, raw := c.do(t, http.MethodGet, path, nil)
			var body struct{ Sandboxes []struct{ ID string } }
			if path == "/api/sandbox" {
				json.Unmarshal(raw, &body.Sandboxes)
			} else {
				json.Unmarshal(raw, &body)
			}
			var ids []string
			for _, s := range body.Sandboxes {
				ids = append(ids, s.ID)
			}
			slices.Sort(ids)
			note("%s: %d %v", path, code, ids)
			for _, o := range open() {
				seen := len(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id != o.SandboxID }))
				if seen > 1 || seen > 0 && !theirs(o) || seen == 0 && theirs(o) && !down && code == http.StatusOK {
					wrong("%s shows %s of %s %d times", path, o.SandboxID, o.AccountID, seen)
				}
			}
			return code, ids
		}
		steps := []func(){
			func() {
				u := append([]string{"nobody"}, users...)[rng.Intn(4)]
				if delete(w.users, c.addr); u != "nobody" {
					w.users[c.addr] = userOf(u, c.addr, 20_000_000)
				}
				if _, isKey := f.accounts.keys[c.addr]; isKey { // whoever gives a wallet up loses the key at its address
					setRevoked(f, c.addr, true)
				}
				note("%s signs in with the wallet", u)
			},
			func() {
				if _, isKey := f.accounts.keys[c.addr]; !isKey {
					account := []string{"acc-co", "acc-a"}[rng.Intn(2)]
					registerKey(f, c.addr, account, "pr-member", "key-member")
					note("the wallet is a key of %s", account)
				}
			},
			func() {
				code, id, raw := c.create(t)
				note("an order: %d %s %s", code, id, codeOf([]byte(raw)))
			},
			func() {
				allowed, _ := app.askLeave(t, f.key)
				code, id, raw := app.create(t)
				note("the wallet lets an app order: %d, and it does: %d %s %s", allowed, code, id, codeOf([]byte(raw)))
			},
			func() {
				for _, o := range open() {
					if o.OrderedByApp == "" || rng.Intn(2) == 0 {
						continue
					}
					code, raw := app.start(t, o.SandboxID)
					note("the app starts %s of %s: %d %s", o.SandboxID, o.AccountID, code, codeOf([]byte(raw)))
					if code < 300 && (down || !theirs(o)) {
						wrong("the start was let through")
					}
				}
			},
			func() {
				code, listed := shown("/api/sandbox")
				if again, account := shown("/v1/account"); code == http.StatusOK && again == http.StatusOK && !slices.Equal(listed, account) {
					wrong("the list and the account differ")
				}
			},
			func() {
				all := open()
				o := all[rng.Intn(len(all))]
				r := append(everyRequestAbout(o.SandboxID)[1:], [2]string{http.MethodPost, "/api/sandbox/" + o.SandboxID + "/start"})[rng.Intn(6)]
				if r[0] == http.MethodDelete && len(all) < 5 {
					return
				}
				before, _ := writes.counted()
				code, raw := c.do(t, r[0], r[1], nil)
				note("%s %s of %s: %d %s", r[0], r[1], o.AccountID, code, codeOf(raw))
				after, _ := writes.counted()
				unwritten := after < before && code == http.StatusInternalServerError
				if code < 300 != theirs(o) && !(down && code >= 300) && !unwritten && codeOf(raw) != "ordered_by_app" {
					wrong("%s", raw)
				}
			},
			func() {
				wall.advance(time.Duration(rng.Intn(6)) * time.Minute)
				if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
					t.Fatal(err)
				}
				note("a pass")
			},
			func() {
				if down = !down; down {
					nothingAnswers(f, w)
				} else {
					f.accounts.failFor.Store(0)
					w.err = nil
				}
				note("nothing answers: %v", down)
			},
			func() {
				writes.fail(1)
				note("the next write about the wallet's user fails")
			},
			func() {
				writes.fail(0)
				f.br.tidyLastKeys() // the next pass would have
				f.br = restarted(f)
				f.br.SetGranteeApps([]string{"attestor"})
				note("the broker begins again")
			},
			func() {
				writes.fail(0)
				f.br.tidyLastKeys()
				wall.advance(time.Minute - time.Duration(wall.Now().Unix()%60)*time.Second)
				for _, o := range open() {
					if o.KeyAddress != c.addr || !IsWalletKeyID(o.KeyID) || o.OpenedAt > wall.Now().Unix()-60 || o.StopAskedAt > 0 {
						continue
					}
					v := d1UsageVerdict(t, f, &o, wall.Now())
					note("%s of %s is told to %s", o.SandboxID, o.AccountID, v)
					if (v == "continue") != (o.AccountID == l.user) {
						wrong("that is not who signs in")
					}
				}
			},
		}
		for range 50 {
			wall.advance(time.Duration(rng.Intn(20)) * time.Second)
			if l.cursor > 0 {
				l.cursor += rng.Int63n(2)
			}
			steps[rng.Intn(len(steps))]()
		}
	})
}

// letGo keeps every question about a wallet until the test lets it go, with the answer of when it was asked.
type letGo struct {
	*walletUsers
	address string
	mu      sync.Mutex
	cursor  int64
	open    bool
	came    chan chan struct{}
}

func (l *letGo) LookupWallet(ctx context.Context, address string) (Key, error) {
	l.mu.Lock()
	user, err := l.walletUsers.LookupWallet(ctx, address)
	user.Cursor = l.cursor
	l.mu.Unlock()
	if address == l.address && !l.open {
		hold := make(chan struct{})
		l.came <- hold
		<-hold
	}
	return user, err
}

// Requests and the pass ask about the same wallet at the same time, while its users change. In whichever order the answers
// come in, the one to the last question counts.
func TestInWhicheverOrderAnswersComeInTheLastQuestionCounts(t *testing.T) {
	randomRuns(t, 160, func(t *testing.T, rng *rand.Rand) {
		f, w, c, wall := walletFixture(t)
		users, orders := []string{"acc-a", "acc-b"}, map[string]*Order{}
		signIn := func(u string) {
			if delete(w.users, c.addr); u != "nobody" {
				w.users[c.addr] = userOf(u, c.addr, 20_000_000)
			}
		}
		for _, u := range users {
			f.accounts.verdicts[u+"/pr-"+u+"/"+WalletKeyID(u, c.addr)] = *userOf(u, c.addr, 20_000_000).Verdict
			signIn(u)
			orders[u] = c.mustCreate(t, u)
		}
		if rng.Intn(2) == 0 {
			registerKey(f, c.addr, "acc-co", "pr-member", "key-member")
			c.do(t, http.MethodGet, "/api/sandbox", nil)
		}
		l := &letGo{walletUsers: w, address: c.addr, cursor: rng.Int63n(2), came: make(chan chan struct{})}
		f.br.Accounts = l
		var log, signedIn []string
		var hold, done []chan struct{}
		shown, answered := map[int][]byte{}, 0
		last := "acc-b"
		for i := range 2 + rng.Intn(4) {
			wall.advance(time.Duration(rng.Intn(2)) * time.Second)
			if rng.Intn(3) > 0 {
				last = append([]string{"nobody"}, users...)[rng.Intn(3)]
				l.mu.Lock()
				signIn(last)
				l.cursor *= 2
				l.mu.Unlock()
			}
			var list []byte
			ask, who := func() { _, list = c.do(t, http.MethodGet, "/api/sandbox", nil) }, "a list"
			if u := users[rng.Intn(2)]; rng.Intn(2) == 0 {
				o := orders[u]
				who, ask = "the pass", func() {
					f.br.readPayer(context.Background(), payer{account: o.AccountID, principal: o.PrincipalID, key: o.KeyID, address: c.addr})
				}
			}
			end := make(chan struct{})
			go func() {
				defer close(end)
				if ask(); who == "a list" {
					l.mu.Lock()
					shown[i] = list
					l.mu.Unlock()
				}
			}()
			hold, done, signedIn = append(hold, <-l.came), append(done, end), append(signedIn, last)
			log = append(log, fmt.Sprintf("question %d, by %s: %s signs in", i+1, who, last))
		}
		wrong := func(format string, args ...any) {
			t.Helper()
			t.Errorf("%s\n!! %s", strings.Join(log, "\n"), fmt.Sprintf(format, args...))
		}
		for _, i := range rng.Perm(len(hold)) {
			close(hold[i])
			<-done[i]
			log = append(log, fmt.Sprintf("answer %d", i+1))
			answered = max(answered, i)
			for u, o := range orders {
				if list, ok := shown[i]; ok && strings.Contains(string(list), o.SandboxID) != (u == signedIn[answered]) {
					wrong("it has the sandbox of %s: %.200s", u, list)
				}
			}
		}
		l.open = true
		wall.advance(time.Minute - time.Duration(wall.Now().Unix()%60)*time.Second)
		for u, o := range orders {
			if v := d1UsageVerdict(t, f, o, wall.Now()); (v == "continue") != (u == last) {
				wrong("the sandbox of %s is told to %s", u, v)
			}
		}
		nothingAnswers(f, w)
		for _, when := range []string{"at once", "after a restart"} {
			_, raw := c.do(t, http.MethodGet, "/api/sandbox", nil)
			for u, o := range orders {
				if strings.Contains(string(raw), o.SandboxID) != (u == last) {
					wrong("%s the list, when nothing answers, has the sandbox of %s: %.200s", when, u, raw)
				}
			}
			f.br = restarted(f)
		}
	})
}
