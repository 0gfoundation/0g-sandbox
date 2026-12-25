package acctbroker

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

type n5JudgesByEnd interface {
	KeyUnusable(ctx context.Context, keyID string, now int64) (bool, error)
}

func n5StoredKey(t *testing.T, f *userFixture) (usable bool, expiresAt int64, markedAt int64, ok bool) {
	t.Helper()
	var u int64
	err := f.store.db.QueryRow(`SELECT usable, expires_at, marked_at FROM key_states WHERE key_id=?`, f.addr).
		Scan(&u, &expiresAt, &markedAt)
	if err != nil {
		return false, 0, 0, false
	}
	return u != 0, expiresAt, markedAt, true
}

// A key ended at noon and its owner gave it another month at one: a request that looks
// the key up finds the old end stored and has to keep the new one.
func n5Fixture(t *testing.T) (*userFixture, *accClock, int64) {
	t.Helper()
	f, _, clock := accFixture(t)
	noon := clock.at.Load() - 3600
	month := clock.at.Load() + 30*86400
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: f.addr, Usable: true,
		ExpiresAt: noon, BegunAt: noon, WrittenAt: noon, Cursor: 5}); err != nil {
		t.Fatal(err)
	}
	own := f.accounts.keys[f.addr]
	extended := own
	extended.ExpiresAt = month
	extended.Verdict = &Verdict{AccountID: own.AccountID, PrincipalID: own.PrincipalID, KeyID: own.KeyID,
		PayerID: own.AccountID, Serve: true, Cursor: 6}
	f.accounts.keys[f.addr] = extended
	return f, clock, month
}

func n5AssertStoredEnd(t *testing.T, f *userFixture, month int64) {
	t.Helper()
	usable, expiresAt, _, ok := n5StoredKey(t, f)
	if !ok || !usable {
		t.Fatalf("after the request the stored key row is usable=%v ok=%v, want a usable row", usable, ok)
	}
	if expiresAt != month {
		t.Fatalf("after the request the stored key ends at %d, want the new end %d", expiresAt, month)
	}
}

type n5CountingStore struct {
	Store
	setKeyState atomic.Int64
}

func (s *n5CountingStore) SetKeyState(ctx context.Context, k KeyState) error {
	s.setKeyState.Add(1)
	return s.Store.SetKeyState(ctx, k)
}

func TestN5ARequestThatOnlyLooksStoresTheExtendedKey(t *testing.T) {
	f, clock, month := n5Fixture(t)
	if key, _, err := f.br.readKeyUsability(context.Background(), f.addr, true); err != nil || !keyUsableNow(key, clock.at.Load()) {
		t.Fatalf("the extended key was not usable: %+v %v", key, err)
	}
	n5AssertStoredEnd(t, f, month)
	s := &n5CountingStore{Store: f.br.Store}
	f.br.Store = s
	for range 100 {
		if _, _, err := f.br.readKeyUsability(context.Background(), f.addr, true); err != nil {
			t.Fatal(err)
		}
	}
	if writes := s.setKeyState.Load(); writes != 0 {
		t.Fatalf("a hundred equal requests wrote the key state %d times, want 0", writes)
	}
}

func TestN5ACreateStoresTheExtendedKey(t *testing.T) {
	f, _, month := n5Fixture(t)
	code, body := f.call(t, http.MethodPost, "/api/sandbox", createBody(f, nil), nil)
	if code != http.StatusOK {
		t.Fatalf("a create of the extended key: %d %s", code, body)
	}
	n5AssertStoredEnd(t, f, month)
}

func TestN5AStartStoresTheExtendedKey(t *testing.T) {
	f, _, month := n5Fixture(t)
	at := f.br.Now().Unix()
	f.br.Now = func() time.Time { return time.Unix(at+600, 0) }
	if code, body := f.call(t, http.MethodPost, "/api/sandbox/"+f.accCreate(t)+"/start", nil, nil); code != http.StatusOK {
		t.Fatalf("a start of the extended key: %d %s", code, body)
	}
	n5AssertStoredEnd(t, f, month)
}

func TestN5AStoredKeyPastItsEndIsUnusableEverywhere(t *testing.T) {
	f, _, clock := accFixture(t)
	ended := clock.at.Load() - 60
	own := f.accounts.keys[f.addr]
	own.ExpiresAt = ended + 3600
	own.Verdict = &Verdict{AccountID: own.AccountID, PrincipalID: own.PrincipalID, KeyID: own.KeyID,
		PayerID: own.AccountID, Serve: true, Cursor: 7}
	f.accounts.keys[f.addr] = own
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: f.addr, Usable: true,
		ExpiresAt: ended, BegunAt: ended, WrittenAt: ended, Cursor: 5}); err != nil {
		t.Fatal(err)
	}
	judge, ok := any(f.store).(n5JudgesByEnd)
	if !ok {
		t.Fatal("the store still judges a key without asking when its end was")
	}
	unusable, err := judge.KeyUnusable(context.Background(), f.addr, clock.at.Load())
	if err != nil {
		t.Fatal(err)
	}
	if !unusable {
		t.Fatal("a stored key whose end has passed counts as usable")
	}
}

func TestN5AMarkedKeyIsReadAgainByARequestThatFindsItWell(t *testing.T) {
	f, _, clock := accFixture(t)
	now := clock.at.Load()
	own := f.accounts.keys[f.addr]
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: f.addr, Usable: true,
		ExpiresAt: own.ExpiresAt, BegunAt: now - 600, WrittenAt: now - 600, Cursor: 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.db.Exec(`UPDATE key_states SET marked_at=? WHERE key_id=?`, now, f.addr); err != nil {
		t.Fatal(err)
	}
	s := &n5CountingStore{Store: f.br.Store}
	f.br.Store = s
	if _, _, err := f.br.readKeyUsability(context.Background(), f.addr, true); err != nil {
		t.Fatal(err)
	}
	if writes := s.setKeyState.Load(); writes != 1 {
		t.Fatalf("a request that found the marked key stored it %d times, want 1", writes)
	}
	if _, _, marked, _ := n5StoredKey(t, f); marked != 0 {
		t.Fatalf("the mark stayed although the request stored a fresh answer: %d", marked)
	}
}

func TestN5AStoredKeyThatStillMatchesWritesNothing(t *testing.T) {
	f, _, clock := accFixture(t)
	now := clock.at.Load()
	own := f.accounts.keys[f.addr]
	if err := f.store.SetKeyState(context.Background(), KeyState{KeyID: f.addr, Usable: true,
		ExpiresAt: own.ExpiresAt, BegunAt: now - 600, WrittenAt: now - 600, Cursor: 5}); err != nil {
		t.Fatal(err)
	}
	s := &n5CountingStore{Store: f.br.Store}
	f.br.Store = s
	if _, _, err := f.br.readKeyUsability(context.Background(), f.addr, true); err != nil {
		t.Fatal(err)
	}
	if writes := s.setKeyState.Load(); writes != 0 {
		t.Fatalf("a request whose answer matches what is stored wrote the key %d times, want 0", writes)
	}
}
