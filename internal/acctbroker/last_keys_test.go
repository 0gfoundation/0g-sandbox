package acctbroker

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"
)

func lastKeyFixture(t *testing.T) (*userFixture, string) {
	t.Helper()
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	code, id := f.createOne(t)
	if code != http.StatusOK || id == "" {
		t.Fatalf("a sandbox to work with: %d %q", code, id)
	}
	if code2, _ := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code2 != http.StatusOK {
		t.Fatalf("warm get: %d", code2)
	}
	return f, id
}

func lastKeyRow(t *testing.T, f *userFixture, address string) (askedAt int64, ok bool) {
	t.Helper()
	err := f.store.db.QueryRow(`SELECT asked_at FROM last_keys WHERE address = ?`, address).Scan(&askedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		t.Fatalf("read last_keys: %v", err)
	}
	return askedAt, true
}

func lastKeyRowCount(t *testing.T, f *userFixture) int {
	t.Helper()
	var n int
	if err := f.store.db.QueryRow(`SELECT COUNT(*) FROM last_keys`).Scan(&n); err != nil {
		t.Fatalf("count last_keys: %v", err)
	}
	return n
}

func TestTheRoutesGoByTheStoredAnswerOfAKeyWhileTheServiceIsAway(t *testing.T) {
	f, id := lastKeyFixture(t)
	f.accounts.failFor.Store(1)
	if code, body := f.call(t, http.MethodGet, "/api/sandbox", nil, nil); code != http.StatusOK {
		t.Fatalf("list while the service is away: %d %s", code, body)
	}
	if code, body := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusOK {
		t.Fatalf("get while the service is away: %d %s", code, body)
	}
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/ssh-access", nil, nil); code != http.StatusOK {
		t.Fatalf("the way into the sandbox while the service is away: %d", code)
	}
	stops := f.prov1.stops.Load()
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusOK {
		t.Fatalf("stop while the service is away: %d", code)
	}
	if f.prov1.stops.Load() != stops+1 {
		t.Fatal("the stop did not reach the provider")
	}
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/archive", nil, nil); code >= 500 {
		t.Fatalf("archive while the service is away: %d", code)
	}
	if code, _ := f.call(t, http.MethodDelete, "/api/sandbox/"+id, nil, nil); code >= 500 {
		t.Fatalf("delete while the service is away: %d", code)
	}
}

func TestEachAnswerOfTheKeyAgainstItsStore(t *testing.T) {
	rows := []struct {
		name    string
		arrange func(t *testing.T, f *userFixture, id string)
		want    int
	}{
		{"the service hangs", func(t *testing.T, f *userFixture, id string) {
			lastKeyWaitLimit = 80 * time.Millisecond
			f.br.Accounts = hangingKeyAccount{f.accounts}
		}, http.StatusOK},
		{"the stored answer is too old", func(t *testing.T, f *userFixture, id string) {
			old := f.br.Now
			f.br.Now = func() time.Time { return old().Add(25 * time.Hour) }
			f.accounts.failFor.Store(1)
		}, http.StatusServiceUnavailable},
		{"the key is not usable by it", func(t *testing.T, f *userFixture, id string) {
			own := f.accounts.keys[f.addr]
			own.Suspended = true
			f.accounts.keys[f.addr] = own
			if code, _ := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusForbidden {
				t.Fatalf("warm get with the unusable key: %d", code)
			}
			f.accounts.failFor.Store(1)
		}, http.StatusServiceUnavailable},
		{"the key has expired since", func(t *testing.T, f *userFixture, id string) {
			expired := f.accounts.keys[f.addr]
			expired.ExpiresAt = f.br.Now().Unix() - 60
			f.accounts.keys[f.addr] = expired
			if code, _ := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusForbidden {
				t.Fatalf("warm get with the expired key: %d", code)
			}
			f.accounts.failFor.Store(1)
		}, http.StatusServiceUnavailable},
		{"there is no stored answer", func(t *testing.T, f *userFixture, id string) {
			if _, err := f.store.db.Exec(`DELETE FROM last_keys`); err != nil {
				t.Fatal(err)
			}
			f.br.lastKeysMu.Lock()
			f.br.lastKeysRows = map[string]heardKey{}
			f.br.lastKeysMu.Unlock()
			f.accounts.failFor.Store(1)
		}, http.StatusServiceUnavailable},
		{"the key is unknown", func(t *testing.T, f *userFixture, id string) {
			f.accounts.lookupHook = func(string) (Key, error) { return Key{}, ErrKeyUnknown }
		}, http.StatusForbidden},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Cleanup(func() { lastKeyWaitLimit = 2 * time.Second })
			f, id := lastKeyFixture(t)
			row.arrange(t, f, id)
			code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil)
			if code != row.want {
				t.Fatalf("the stop: %d, want %d", code, row.want)
			}
			if row.name == "the key is unknown" {
				if _, ok := lastKeyRow(t, f, f.addr); ok {
					t.Fatal("the unknown key left its stored answer behind")
				}
			}
		})
	}
}

type hangingKeyAccount struct{ *stubAccount }

func (h hangingKeyAccount) LookupKey(ctx context.Context, address string) (Key, error) {
	if h.lookups.Load() == 0 && ctx.Err() == nil {
		h.lookups.Add(1)
	}
	select {
	case <-time.After(2 * time.Second):
	case <-ctx.Done():
	}
	return Key{}, errors.New("the service does not answer")
}

func TestAStopThatComesAfterAKeyAnsweredLately(t *testing.T) {
	lastKeyWaitLimit = 80 * time.Millisecond
	t.Cleanup(func() { lastKeyWaitLimit = 2 * time.Second })
	f, id := lastKeyFixture(t)
	f.br.Accounts = hangingKeyAccount{f.accounts}
	began := time.Now()
	code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil)
	late := time.Since(began)
	if code != http.StatusOK {
		t.Fatalf("the stop waits for the hanging service only while the stored answer holds: %d", code)
	}
	if late > 400*time.Millisecond {
		t.Fatalf("the stop took %s for a hanging service with a stored answer at hand", late)
	}
}

func TestAStopOnBehalfOfAKey(t *testing.T) {
	f, id := lastKeyFixture(t)
	caller, addr := d11SecondKey(t, f, true)
	if code, _ := caller.do(t, http.MethodGet, "/api/sandbox/"+id, nil); code != http.StatusOK {
		t.Fatalf("the second key's warm get: %d", code)
	}
	_ = addr
	f.accounts.failFor.Store(1)
	if code, _ := caller.do(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil); code != http.StatusOK {
		t.Fatalf("a stop on behalf of a key while the service is away: %d", code)
	}
}

func TestTheBackgroundPassStoresTheAnswerOfAKey(t *testing.T) {
	f := newUserFixture(t)
	f.addListings()
	f.br.ProviderGateway = NewGateway(f.br.Key, f.br.AppID, false)
	own := f.accounts.keys[f.addr]
	if err := f.br.readPayer(context.Background(), payer{account: own.AccountID, principal: own.PrincipalID, key: own.KeyID, address: f.addr}); err != nil {
		t.Fatal(err)
	}
	f.accounts.failFor.Store(1)
	if _, ok := lastKeyRow(t, f, f.addr); !ok {
		t.Fatal("the background pass wrote nothing about the key")
	}
}

// The clock was set back: the answer that came last still counts, though the stored one seems to be from later.
func TestAnAnswerFromAheadOfTheClockIsReplaced(t *testing.T) {
	f, id := lastKeyFixture(t)
	if _, err := f.store.db.Exec(`UPDATE last_keys SET asked_at = ? WHERE address = ?`, f.br.Now().Unix()+3600, f.addr); err != nil {
		t.Fatal(err)
	}
	f.br = restarted(f)
	revoked := f.accounts.keys[f.addr]
	revoked.Suspended = true
	f.accounts.lookupHook = func(string) (Key, error) { return revoked, nil }
	if code, _ := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusForbidden {
		t.Fatalf("a revoked key: %d", code)
	}
	f.accounts.lookupHook = nil
	f.accounts.failFor.Store(1)
	for _, when := range []string{"at once", "after a restart"} {
		if code, _ := f.call(t, http.MethodGet, "/api/sandbox/"+id, nil, nil); code != http.StatusServiceUnavailable {
			t.Errorf("%s, by a key that was revoked: %d, want 503", when, code)
		}
		f.br = restarted(f)
	}
}

func TestOneAddressIsWrittenAtMostEveryTenMinutes(t *testing.T) {
	f, id := lastKeyFixture(t)
	asked, ok := lastKeyRow(t, f, f.addr)
	if !ok {
		t.Fatal("warm nothing stored")
	}
	_ = id
	if _, _, err := f.br.readKeyUsability(context.Background(), f.addr, true); err != nil {
		t.Fatal(err)
	}
	if again, _ := lastKeyRow(t, f, f.addr); again != asked {
		t.Fatalf("the second read rewrote the stored time %d -> %d", asked, again)
	}
}

func TestTheDailyCleanupRemovesARowNobodyLookedUp(t *testing.T) {
	f, id := lastKeyFixture(t)
	old := f.br.Now
	f.br.Now = func() time.Time { return old().Add(25 * time.Hour) }
	if err := f.br.CleanOldRows(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := lastKeyRowCount(t, f); n != 0 {
		t.Fatalf("the cleanup left %d rows nobody has looked up", n)
	}
	f.accounts.failFor.Store(1)
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/stop", nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("the stop after the cleanup: %d, want 503", code)
	}
}

func TestCreateStartGrantAndAccountRefuseTheStoredAnswer(t *testing.T) {
	f, id := lastKeyFixture(t)
	f.accounts.failFor.Store(1)
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil); code != http.StatusServiceUnavailable {
		t.Fatalf("create with a stored answer at hand: %d, want 503", code)
	}
	f.accounts.failFor.Store(1)
	if code, _ := f.call(t, http.MethodPost, "/api/sandbox/"+id+"/start", nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("start with a stored answer at hand: %d, want 503", code)
	}
	f.accounts.failFor.Store(1)
	if code, _ := f.call(t, http.MethodGet, "/v1/account", nil, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("account view with a stored answer at hand: %d, want 503", code)
	}
}
