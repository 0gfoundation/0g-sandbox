package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type lookupsWithTheirTime struct {
	*stubAccount
	mu    sync.Mutex
	given []time.Duration
}

func (l *lookupsWithTheirTime) LookupKey(ctx context.Context, address string) (Key, error) {
	end, ok := ctx.Deadline()
	if ok {
		l.mu.Lock()
		l.given = append(l.given, time.Until(end))
		l.mu.Unlock()
	}
	return l.stubAccount.LookupKey(ctx, address)
}

func (l *lookupsWithTheirTime) last() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.given) == 0 {
		return 0
	}
	return l.given[len(l.given)-1]
}

func TestOnlyWhatMayGoByAStoredAnswerWaitsLess(t *testing.T) {
	f, id := lastKeyFixture(t)
	timed := &lookupsWithTheirTime{stubAccount: f.accounts}
	f.br.Accounts = timed
	for _, c := range []struct {
		name, method, path string
		body               []byte
		short              bool
	}{
		{"list", http.MethodGet, "/api/sandbox", nil, true},
		{"get", http.MethodGet, "/api/sandbox/" + id, nil, true},
		{"the way in", http.MethodPost, "/api/sandbox/" + id + "/ssh-access", nil, true},
		{"the account", http.MethodGet, "/v1/account", nil, false},
		{"start", http.MethodPost, "/api/sandbox/" + id + "/start", nil, false},
		{"create", http.MethodPost, "/api/sandbox", createBody(f, nil), false},
		{"stop", http.MethodPost, "/api/sandbox/" + id + "/stop", nil, true},
		{"archive", http.MethodPost, "/api/sandbox/" + id + "/archive", nil, true},
		{"delete", http.MethodDelete, "/api/sandbox/" + id, nil, true},
	} {
		before := len(timed.given)
		code, body := f.call(t, c.method, c.path, c.body, nil)
		if len(timed.given) == before {
			t.Fatalf("%s asked nobody about the key: %d %s", c.name, code, body)
		}
		if got := timed.last(); (got <= lastKeyWaitLimit) != c.short || got > keyLookupLimit {
			t.Errorf("%s gave the lookup %s; may it go by the stored answer: %v", c.name, got, c.short)
		}
	}
}

func TestAFirstRequestGivesTheLookupItsWholeTime(t *testing.T) {
	f := newUserFixture(t)
	timed := &lookupsWithTheirTime{stubAccount: f.accounts}
	f.br.Accounts = timed
	if code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil); code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	if got := timed.last(); got <= lastKeyWaitLimit {
		t.Fatalf("a wallet nobody has asked about yet was given only %s", got)
	}
}

func TestWhoOnlyCreatedMayStopWhileTheServiceIsAway(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, id := f.createOne(t)
	if code != http.StatusOK || id == "" {
		t.Fatalf("create: %d %q", code, id)
	}
	f.accounts.failFor.Store(1)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("the stop of who has only created so far: %d %s", code, body)
	}
}

type brokenLastKeys struct {
	*SQLiteStore
	broken atomic.Bool
}

func (s *brokenLastKeys) AllLastKeys(ctx context.Context) (map[string]LastKey, error) {
	if s.broken.Load() {
		return nil, errors.New("the database is locked")
	}
	return s.SQLiteStore.AllLastKeys(ctx)
}

func TestLastKeysThatCouldNotBeReadAreReadLater(t *testing.T) {
	f, id := lastKeyFixture(t)
	store := &brokenLastKeys{SQLiteStore: f.store}
	store.broken.Store(true)
	f.br.Store = store
	f.br.lastKeysMu.Lock()
	f.br.lastKeysRows, f.br.lastKeysWritten, f.br.lastKeysLoaded = nil, nil, false
	f.br.lastKeysMu.Unlock()
	f.accounts.failFor.Store(1)
	if code, _ := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("a get while neither the service nor the table can be read: %d, want 503", code)
	}
	store.broken.Store(false)
	if code, body := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusOK {
		t.Fatalf("a get once the table can be read again: %d %s", code, body)
	}
}

func TestARestartedBrokerKnowsTheLastKeys(t *testing.T) {
	f, id := lastKeyFixture(t)
	f.br.lastKeysMu.Lock()
	f.br.lastKeysRows, f.br.lastKeysWritten, f.br.lastKeysLoaded = nil, nil, false
	f.br.lastKeysMu.Unlock()
	f.accounts.failFor.Store(1)
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("a stop after a restart in the middle of an outage: %d %s", code, body)
	}
}

func TestAnAnswerAskedForEarlierLosesInMemoryToo(t *testing.T) {
	f, id := lastKeyFixture(t)
	var now atomic.Int64
	now.Store(f.br.Now().Unix() + 700)
	f.br.Now = func() time.Time { return time.Unix(now.Load(), 0) }
	usable := f.accounts.keys[f.addr]
	revoked := usable
	revoked.Suspended = true
	asked, goOn := make(chan struct{}), make(chan struct{})
	var calls atomic.Int64
	f.accounts.lookupHook = func(string) (Key, error) {
		if calls.Add(1) == 1 {
			close(asked)
			<-goOn
			return usable, nil
		}
		return revoked, nil
	}
	first := make(chan error, 1)
	go func() {
		_, _, err := f.br.readKeyUsability(context.Background(), f.addr, true)
		first <- err
	}()
	<-asked
	now.Add(1)
	if _, _, err := f.br.readKeyUsability(context.Background(), f.addr, true); err != nil {
		t.Fatal(err)
	}
	close(goOn)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	f.accounts.lookupHook = nil
	f.accounts.failFor.Store(1)
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("a stop by a key that the later answer called revoked: %d, want 503", code)
	}
	if row, ok := f.br.lastKeyOf(strings.ToUpper(f.addr)); !ok || row.Usable {
		t.Fatalf("what is remembered of the key: %+v %v", row, ok)
	}
}

func TestTheDailyCleanupEndsWhatIsRememberedToo(t *testing.T) {
	f, _ := lastKeyFixture(t)
	old := f.br.Now
	f.br.Now = func() time.Time { return old().Add(25 * time.Hour) }
	if err := f.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.br.lastKeysMu.Lock()
	defer f.br.lastKeysMu.Unlock()
	if len(f.br.lastKeysRows) != 0 || len(f.br.lastKeysWritten) != 0 {
		t.Fatalf("still remembered: %d answers, %d times", len(f.br.lastKeysRows), len(f.br.lastKeysWritten))
	}
}

func TestTheBackgroundPassForgetsAKeyNobodyKnows(t *testing.T) {
	f, id := lastKeyFixture(t)
	own := f.accounts.keys[f.addr]
	f.accounts.lookupHook = func(string) (Key, error) { return Key{}, ErrKeyUnknown }
	if err := f.br.readPayer(context.Background(), payer{account: own.AccountID, principal: own.PrincipalID, key: own.KeyID, address: f.addr}); err != nil {
		t.Fatal(err)
	}
	if _, ok := lastKeyRow(t, f, f.addr); ok {
		t.Fatal("the unknown key left its stored answer behind")
	}
	f.accounts.lookupHook = nil
	f.accounts.failFor.Store(1)
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("a stop by a key that nobody knows any more: %d, want 503", code)
	}
}

func TestANewGrantRefusesTheStoredAnswer(t *testing.T) {
	f, _, appAddr := g2GranteeFixture(t)
	if code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil); code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	f.accounts.failFor.Store(1)
	grant := g2GrantBody([]string{"stop"}, g2Future())
	hdr := g2Sign(t, f, http.MethodPost, "/api/grants", grant, f.key, appAddr, json.RawMessage(grant))
	if code, body := g2Call(t, f, http.MethodPost, "/api/grants", grant, hdr); code != http.StatusServiceUnavailable {
		t.Fatalf("a new grant while the service is away: %d %s, want 503", code, body)
	}
}

func TestAKeyWhoseExpiryPassesDuringAnOutageEndsThere(t *testing.T) {
	f, id := lastKeyFixture(t)
	start := f.br.Now()
	var later atomic.Int64
	f.br.Now = func() time.Time { return start.Add(time.Duration(later.Load()) * time.Second) }
	own := f.accounts.keys[f.addr]
	own.ExpiresAt = start.Unix() + 3600
	f.accounts.keys[f.addr] = own
	if code, body := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusOK {
		t.Fatalf("get: %d %s", code, body)
	}
	f.accounts.failFor.Store(1)
	later.Store(3599)
	if code, body := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusOK {
		t.Fatalf("a get a second before the key expires: %d %s", code, body)
	}
	later.Store(3600)
	if code, _ := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("a get when the key has expired: %d, want 503", code)
	}
}

func TestTheSameAnswerIsWrittenOnceInTenMinutes(t *testing.T) {
	f, _ := lastKeyFixture(t)
	start := f.br.Now()
	first, ok := lastKeyRow(t, f, f.addr)
	if !ok {
		t.Fatal("nothing is stored about the key")
	}
	for _, c := range []struct {
		after   time.Duration
		written bool
	}{{5 * time.Minute, false}, {11 * time.Minute, true}} {
		f.br.Now = func() time.Time { return start.Add(c.after) }
		if _, _, err := f.br.readKeyUsability(context.Background(), f.addr, true); err != nil {
			t.Fatal(err)
		}
		if at, _ := lastKeyRow(t, f, f.addr); (at != first) != c.written {
			t.Errorf("%s after the first answer the stored time is %d, before %d; written again: want %v", c.after, at, first, c.written)
		}
	}
}
