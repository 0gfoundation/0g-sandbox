package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// walletUsers also says who signs in with a wallet.
type walletUsers struct {
	*stubAccount
	users map[string]Key
	err   error
	asked atomic.Int64
}

func (w *walletUsers) LookupWallet(ctx context.Context, address string) (Key, error) {
	w.asked.Add(1)
	if w.err != nil {
		return Key{}, w.err
	}
	user, ok := w.users[address]
	if !ok {
		return Key{}, ErrKeyUnknown
	}
	return user, nil
}

func userOf(account, address string, live int64) Key {
	id, share := WalletKeyID(account, address), live/4
	return Key{AccountID: account, PrincipalID: "pr-" + account, KeyID: id, Role: "owner", Products: []string{"sandbox"},
		Verdict: &Verdict{Serve: true, AccountID: account, PrincipalID: "pr-" + account, KeyID: id, PayerID: account, LiveMicros: &live,
			Scopes: []Scope{{Kind: "payer", ID: account, LeftMicros: &share}, {Kind: "account", ID: account}}}}
}

// walletFixture: a wallet that is no key of any account, and whose user has the account acc-w.
func walletFixture(t *testing.T) (*userFixture, *walletUsers, *d11Caller, *clockBox) {
	t.Helper()
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	wall := &clockBox{t: time.Unix(1800000000, 0)}
	f.br.Now = wall.Now
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	c := &d11Caller{f: f, key: key, addr: strings.ToLower(crypto.PubkeyToAddress(key.PublicKey).Hex())}
	w := &walletUsers{stubAccount: f.accounts, users: map[string]Key{c.addr: userOf("acc-w", c.addr, 20_000_000)}}
	f.accounts.verdicts["acc-w/pr-acc-w/"+WalletKeyID("acc-w", c.addr)] = *w.users[c.addr].Verdict
	f.br.Accounts = w
	return f, w, c, wall
}

// forgets takes the last answers about a wallet away.
func (f *userFixture) forgets(t *testing.T, address string) {
	t.Helper()
	if _, err := f.store.db.Exec(`DELETE FROM last_keys WHERE address IN (?,?)`, address, walletRow(address)); err != nil {
		t.Fatal(err)
	}
	f.br.lastKeysMu.Lock()
	defer f.br.lastKeysMu.Unlock()
	delete(f.br.lastKeysRows, address)
	delete(f.br.lastKeysRows, walletRow(address))
}

// restarted is the broker after its process ended and began again: what it had in memory is gone.
func restarted(f *userFixture) *Broker {
	old := f.br
	return &Broker{Store: old.Store, AppID: old.AppID, Key: old.Key, SignerAddress: old.SignerAddress, Accounts: old.Accounts, Now: old.Now,
		Resolver: old.Resolver, OwnerReader: old.OwnerReader, InfoClient: old.InfoClient, Approved: old.Approved, CodeReader: old.CodeReader,
		ProviderGateway: old.ProviderGateway, userNonces: newTestNonceStore(), orderIDs: old.orderIDs}
}

func (c *d11Caller) create(t *testing.T) (code int, id string, body string) {
	t.Helper()
	code, raw := c.do(t, http.MethodPost, "/api/sandbox", createBody(c.f, nil))
	var parsed struct {
		ID string `json:"id"`
	}
	json.Unmarshal(raw, &parsed)
	return code, parsed.ID, string(raw)
}

func (c *d11Caller) mustCreate(t *testing.T, account string) *Order {
	t.Helper()
	code, id, body := c.create(t)
	if code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	return orderOf(t, c.f, account, id)
}

func orderOf(t *testing.T, f *userFixture, account, id string) *Order {
	t.Helper()
	orders, err := f.store.ListOrdersByAccount(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	for i := range orders {
		if orders[i].SandboxID == id {
			return &orders[i]
		}
	}
	t.Fatalf("%s has no order of %s", account, id)
	return nil
}

func codeOf(raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	json.Unmarshal(raw, &e)
	return e.Error
}

func TestAWalletPaysFromTheAccountOfWhoeverSignsInWithIt(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	order := c.mustCreate(t, "acc-w")
	if order.KeyID != "wallet:acc-w:"+c.addr || order.PrincipalID != "pr-acc-w" || order.KeyAddress != c.addr {
		t.Fatalf("the order is of %s, %s, %s", order.PrincipalID, order.KeyID, order.KeyAddress)
	}
	path := "/api/sandbox/" + order.SandboxID
	for _, step := range [][2]string{{http.MethodGet, path}, {http.MethodGet, "/api/sandbox"}, {http.MethodPost, path + "/stop"},
		{http.MethodPost, path + "/start"}} {
		if code, body := c.do(t, step[0], step[1], nil); code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", step[0], step[1], code, body)
		}
	}
	if again := orderOf(t, f, "acc-w", order.SandboxID); again.KeyID != order.KeyID || again.PrincipalID != order.PrincipalID {
		t.Fatalf("after its start the order is of %s, %s", again.PrincipalID, again.KeyID)
	}
	code, body := c.do(t, http.MethodGet, "/v1/account", nil)
	var seen map[string]any
	json.Unmarshal(body, &seen)
	if code != http.StatusOK || seen["account_id"] != "acc-w" || seen["principal_id"] != "pr-acc-w" || seen["key_id"] != "" || seen["key_address"] != c.addr {
		t.Fatalf("the account: %d %s", code, body)
	}
	wall.advance(6 * time.Minute)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v := d1UsageVerdict(t, f, order, wall.Now()); v != "continue" {
		t.Fatalf("the sandbox of a wallet is told to %s", v)
	}
	asked := w.asked.Load()
	if code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil); code != http.StatusOK || w.asked.Load() != asked {
		t.Fatalf("a registered key: %d %s, and %d more questions about its wallet", code, body, w.asked.Load()-asked)
	}
}

func TestWhoPaysForWhatAWalletSigns(t *testing.T) {
	usable := Key{AccountID: "acc-k", PrincipalID: "pr-k", KeyID: "key-k", Role: "owner", Products: []string{"sandbox"}, Verdict: &Verdict{Serve: true}}
	revoked, expired, other := usable, usable, usable
	revoked.Suspended, expired.ExpiresAt, other.Products = true, 1, []string{"storage"}
	down := errors.New("the service is away")
	const nobody = "nobody"
	for _, tc := range []struct {
		name     string
		key      *Key
		keyErr   error
		user     bool
		userErr  error
		answered bool // before, about any wallet
		account  string
		code     string
	}{
		{name: "a key that may be used", key: &usable, user: true, account: "acc-k"},
		{name: "a revoked key", key: &revoked, user: true, account: "acc-w"},
		{name: "an expired key", key: &expired, user: true, account: "acc-w"},
		{name: "a key for something else", key: &other, user: true, account: "acc-w"},
		{name: "no key", user: true, account: "acc-w"},
		{name: "a revoked key and nobody signs in", key: &revoked, account: nobody, code: "key_not_usable"},
		{name: "no key and nobody signs in", account: nobody, code: "unknown_key"},
		{name: "no key, and we were never told", userErr: ErrWalletsNotAnswered, account: nobody, code: "unknown_key"},
		{name: "a revoked key, and we were never told", key: &revoked, userErr: ErrWalletsNotAnswered, account: nobody, code: "key_not_usable"},
		{name: "no key, and we are not told any more", userErr: ErrWalletsNotAnswered, answered: true, account: nobody, code: "account_unavailable"},
		{name: "a revoked key, and we are not told any more", key: &revoked, userErr: ErrWalletsNotAnswered, answered: true, account: nobody, code: "account_unavailable"},
		{name: "no key, and the question fails", userErr: down, account: nobody, code: "account_unavailable"},
		{name: "a revoked key, and the question fails", key: &revoked, userErr: down, account: nobody, code: "account_unavailable"},
		{name: "the question about the key fails", keyErr: down, user: true, account: nobody, code: "account_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, _ := walletFixture(t)
			if tc.answered {
				if code, body := c.do(t, http.MethodGet, "/v1/account", nil); code != http.StatusOK {
					t.Fatalf("the first question: %d %s", code, body)
				}
				f.forgets(t, c.addr)
			}
			if !tc.user {
				delete(w.users, c.addr)
			}
			w.err = tc.userErr
			f.accounts.lookupHook = func(string) (Key, error) {
				switch {
				case tc.keyErr != nil:
					return Key{}, tc.keyErr
				case tc.key == nil:
					return Key{}, ErrKeyUnknown
				}
				return *tc.key, nil
			}
			code, body := c.do(t, http.MethodGet, "/v1/account", nil)
			var seen struct {
				AccountID string `json:"account_id"`
			}
			json.Unmarshal(body, &seen)
			if tc.account != nobody {
				if code != http.StatusOK || seen.AccountID != tc.account {
					t.Fatalf("%d %s, want the account %s", code, body, tc.account)
				}
				return
			}
			want := http.StatusForbidden
			if tc.code == "account_unavailable" {
				want = http.StatusServiceUnavailable
			}
			if code != want || codeOf(body) != tc.code {
				t.Fatalf("%d %s, want %d %s", code, body, want, tc.code)
			}
		})
	}
}

// Not being told any more who signs in with a wallet says nothing about the wallet: what it ordered goes on.
func TestASandboxOfAWalletGoesOnWhileWeAreNotTold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *userFixture)
	}{
		{"the same process", func(*userFixture) {}},
		{"after a restart", func(f *userFixture) { f.br = restarted(f) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, wall := walletFixture(t)
			order := c.mustCreate(t, "acc-w")
			tc.change(f)
			w.err = ErrWalletsNotAnswered
			for i := 0; i < 3; i++ {
				wall.advance(6 * time.Minute)
				if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if v := d1UsageVerdict(t, f, order, wall.Now()); v != "continue" {
				t.Fatalf("the sandbox is told to %s", v)
			}
			path := "/api/sandbox/" + order.SandboxID
			if code, _, body := c.create(t); code != http.StatusServiceUnavailable || codeOf([]byte(body)) != "account_unavailable" {
				t.Fatalf("a create: %d %s", code, body)
			}
			if code, body := c.do(t, http.MethodPost, path+"/start", nil); code != http.StatusServiceUnavailable {
				t.Fatalf("a start: %d %s", code, body)
			}
			for _, step := range [][2]string{{http.MethodGet, "/api/sandbox"}, {http.MethodGet, path}, {http.MethodPost, path + "/stop"}, {http.MethodDelete, path}} {
				if code, body := c.do(t, step[0], step[1], nil); code != http.StatusOK {
					t.Fatalf("%s %s: %d %s", step[0], step[1], code, body)
				}
			}
		})
	}
}

func TestTheSandboxesOfAWalletThatItsUserGaveUpStop(t *testing.T) {
	for _, tc := range []struct {
		name    string
		happens func(w *walletUsers, address string)
		get     int
		code    string
	}{
		{"nobody signs in with it", func(w *walletUsers, a string) { delete(w.users, a) }, http.StatusForbidden, "unknown_key"},
		{"somebody else does", func(w *walletUsers, a string) { w.users[a] = userOf("acc-new", a, 20_000_000) }, http.StatusNotFound, "not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, w, c, wall := walletFixture(t)
			order := c.mustCreate(t, "acc-w")
			tc.happens(w, c.addr)
			wall.advance(6 * time.Minute)
			if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
				t.Fatal(err)
			}
			if v := d1UsageVerdict(t, f, order, wall.Now()); v != "stop" {
				t.Fatalf("the sandbox is told to %s", v)
			}
			if code, body := c.do(t, http.MethodGet, "/api/sandbox/"+order.SandboxID, nil); code != tc.get || codeOf(body) != tc.code {
				t.Fatalf("the wallet asks for the sandbox: %d %s, want %d %s", code, body, tc.get, tc.code)
			}
		})
	}
}

// An address is a key once and for all: whoever revoked it can still pay by signing in with that wallet.
func TestAfterItsKeyIsRevokedAWalletPaysAnew(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	f.accounts.keys[c.addr] = Key{AccountID: "acc-w", PrincipalID: "pr-acc-w", KeyID: "key-w", Role: "owner", Products: []string{"sandbox"}}
	f.accounts.verdicts["acc-w/pr-acc-w/key-w"] = *w.users[c.addr].Verdict
	first := c.mustCreate(t, "acc-w")
	if first.KeyID != "key-w" || w.asked.Load() != 0 {
		t.Fatalf("the first order is of %s, %d questions about the wallet", first.KeyID, w.asked.Load())
	}
	revoked := f.accounts.keys[c.addr]
	revoked.Suspended = true
	f.accounts.keys[c.addr] = revoked
	wall.advance(6 * time.Minute)
	if err := f.br.RefreshOpenOrderTriples(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v := d1UsageVerdict(t, f, first, wall.Now()); v != "stop" {
		t.Fatalf("the sandbox of the revoked key is told to %s", v)
	}
	second := c.mustCreate(t, "acc-w")
	if second.KeyID != WalletKeyID("acc-w", c.addr) {
		t.Fatalf("the second order is of %s", second.KeyID)
	}
	if v := d1UsageVerdict(t, f, second, wall.Now()); v != "continue" {
		t.Fatalf("the sandbox that the wallet ordered since is told to %s", v)
	}
	if code, body := c.do(t, http.MethodPost, "/api/sandbox/"+first.SandboxID+"/start", nil); code != http.StatusOK {
		t.Fatalf("the first sandbox started anew: %d %s", code, body)
	}
	if again := orderOf(t, f, "acc-w", first.SandboxID); again.KeyID != second.KeyID {
		t.Fatalf("started anew the first sandbox is paid by %s", again.KeyID)
	}
}

func TestAnOwnerSeesWhatTheAccountHolds(t *testing.T) {
	f, w, c, _ := walletFixture(t)
	view := func() (balance, left any) {
		t.Helper()
		code, body := c.do(t, http.MethodGet, "/v1/account", nil)
		var seen map[string]any
		json.Unmarshal(body, &seen)
		if _, ok := seen["balance_micros"]; code != http.StatusOK || !ok {
			t.Fatalf("%d %s", code, body)
		}
		return seen["balance_micros"], seen["left_micros"]
	}
	set := func(change func(k *Key)) {
		k := userOf("acc-w", c.addr, 20_000_000)
		change(&k)
		w.users[c.addr] = k
	}
	if balance, left := view(); balance != 20_000_000.0 || left != 5_000_000.0 {
		t.Fatalf("balance %v, left %v", balance, left)
	}
	set(func(k *Key) { k.Verdict.LiveMicros = nil })
	if balance, _ := view(); balance != nil {
		t.Fatalf("a balance that nobody named: %v", balance)
	}
	set(func(k *Key) { k.Role = "member" })
	if balance, _ := view(); balance != nil {
		t.Fatalf("a member sees %v", balance)
	}
	set(func(k *Key) { k.Verdict.PayerID = "acc-boss" })
	if balance, _ := view(); balance != nil {
		t.Fatalf("whoever is paid for sees %v of the one that pays", balance)
	}
	set(func(k *Key) { *k.Verdict.LiveMicros, *k.Verdict.Scopes[0].LeftMicros = -40, 0 })
	if balance, left := view(); balance != -40.0 || left != 0.0 {
		t.Fatalf("an account that owes: balance %v, left %v", balance, left)
	}
	set(func(*Key) {})
	v1WaitingRow(t, f, "sbx-wait", "acc-w", "pr-acc-w", WalletKeyID("acc-w", c.addr), 30)
	if balance, left := view(); balance != 20_000_000.0-30 || left != 5_000_000.0-30 {
		t.Fatalf("with 30 waiting: balance %v, left %v", balance, left)
	}
}

func TestThatNobodyTellsUsOfWalletsIsSaidOnceAnHour(t *testing.T) {
	f, w, c, wall := walletFixture(t)
	core, logs := observer.New(zap.WarnLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	w.err = ErrWalletsNotAnswered
	ask := func(times int) int {
		for i := 0; i < times; i++ {
			c.do(t, http.MethodGet, "/v1/account", nil)
		}
		return logs.FilterMessageSnippet("who signs in with a wallet").Len()
	}
	if n := ask(5); n != 1 {
		t.Fatalf("said %d times at first", n)
	}
	wall.advance(59 * time.Minute)
	if n := ask(5); n != 1 {
		t.Fatalf("said %d times within the hour", n)
	}
	wall.advance(time.Minute)
	if n := ask(5); n != 2 {
		t.Fatalf("said %d times after the hour", n)
	}
	f.br.Accounts = f.accounts
	if code, body := c.do(t, http.MethodGet, "/v1/account", nil); code != http.StatusForbidden || codeOf(body) != "unknown_key" {
		t.Fatalf("a service without the question: %d %s", code, body)
	}
}
