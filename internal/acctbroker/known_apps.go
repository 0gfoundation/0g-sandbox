package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"
)

var (
	knownWaitLimit   = 2 * time.Second
	lastKeyWaitLimit = 2 * time.Second
	knownRetryEvery  = 5 * time.Second
	knownStoreEvery  = 10 * time.Minute
	knownStoreLimit  = 5 * time.Second
)

const IdentityMaxAgeSecsDefault = 86400

type storedIdentity struct {
	Signer     string
	Pins       []string
	VerifiedAt int64
}

type appIdentityStore interface {
	StoreAppIdentity(ctx context.Context, appID, signer string, pins []string, verifiedAt int64) error
	DeleteAppIdentity(ctx context.Context, appID string) error
	LoadAppIdentities(ctx context.Context) (map[string]storedIdentity, error)
}

type knownIdentity struct {
	signer     common.Address
	pins       []string
	verifiedAt time.Time
}

type identityBook struct {
	mu        sync.Mutex
	apps      map[string]knownIdentity
	lastWrite map[string]time.Time
	failed    map[string]time.Time
	failedErr map[string]error
	dbLogged  bool
}

func (b *Broker) identityMaxAge() time.Duration {
	if b.IdentityMaxAgeSecs <= 0 {
		return 0
	}
	return time.Duration(b.IdentityMaxAgeSecs) * time.Second
}

func (b *Broker) identityBook() *identityBook {
	b.identityOnce.Do(func() {
		b.identity = b.loadIdentityBook()
	})
	return b.identity
}

func (b *Broker) loadIdentityBook() *identityBook {
	book := &identityBook{
		apps: map[string]knownIdentity{}, lastWrite: map[string]time.Time{},
		failed: map[string]time.Time{}, failedErr: map[string]error{},
	}
	st, ok := b.Store.(appIdentityStore)
	if !ok {
		return book
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := st.LoadAppIdentities(ctx)
	if err != nil {
		book.logDBOnce(err)
		return book
	}
	for appID, row := range rows {
		signer := common.HexToAddress(row.Signer)
		if signer == (common.Address{}) || len(row.Pins) == 0 {
			continue
		}
		book.apps[appID] = knownIdentity{signer: signer, pins: append([]string(nil), row.Pins...), verifiedAt: time.Unix(row.VerifiedAt, 0)}
	}
	return book
}

func (book *identityBook) logDBOnce(err error) {
	book.mu.Lock()
	defer book.mu.Unlock()
	if book.dbLogged {
		return
	}
	book.dbLogged = true
	zap.L().Warn("the identity table could not be read or written", zap.Error(err))
}

func (book *identityBook) markFailed(appID string, err error, at time.Time) {
	book.mu.Lock()
	defer book.mu.Unlock()
	book.failed[appID] = at
	book.failedErr[appID] = fmt.Errorf("%w: %v", errLookupTimedOut, err)
}

func (book *identityBook) coolingDown(appID string, now time.Time) bool {
	book.mu.Lock()
	defer book.mu.Unlock()
	return now.Sub(book.failed[appID]) < knownRetryEvery
}

func (book *identityBook) lastFailedErr(appID string) error {
	book.mu.Lock()
	defer book.mu.Unlock()
	return book.failedErr[appID]
}

// rememberIdentity writes down what a lookup verified, at the moment that
// lookup ended, whoever asked for it or not. A lookup that a not-verified word
// withdrew brings nothing of the app back, so nothing of it is written.
func (b *Broker) rememberIdentity(appID string, entry resolvedApp) {
	now := b.Now()
	book := b.identityBook()
	book.mu.Lock()
	old, had := book.apps[appID]
	pins := append([]string(nil), entry.tlsPins...)
	book.apps[appID] = knownIdentity{signer: entry.signer, pins: pins, verifiedAt: now}
	write := !had || old.signer != entry.signer || !samePins(old.pins, pins) ||
		now.Sub(book.lastWrite[appID]) >= knownStoreEvery
	if write {
		book.lastWrite[appID] = now
	}
	book.mu.Unlock()
	if !write {
		return
	}
	st, ok := b.Store.(appIdentityStore)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), knownStoreLimit)
	defer cancel()
	if err := st.StoreAppIdentity(ctx, appID, strings.ToLower(entry.signer.Hex()), pins, now.Unix()); err != nil {
		book.logDBOnce(err)
	}
}

func samePins(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// forgetAppIdentity drops what the broker remembers about an app that a
// definite word said is not verified: whoever finds that word, a lookup, the
// code reader or the registry, forgets the app's identity at once, in memory
// and in the database. Nothing a lookup began before the word wrote down is
// kept, and a lookup that began after it is not touched, so whoever asks next
// asks anew.
func (b *Broker) forgetAppIdentity(appID string) {
	b.resolverMu.Lock()
	if b.resolverCache != nil {
		delete(b.resolverCache, appID)
	}
	if call, running := b.resolverCalls[appID]; running {
		call.void = true
	}
	b.resolverMu.Unlock()
	book := b.identityBook()
	book.mu.Lock()
	delete(book.apps, appID)
	book.mu.Unlock()
	st, ok := b.Store.(appIdentityStore)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), knownStoreLimit)
	defer cancel()
	if err := st.DeleteAppIdentity(ctx, appID); err != nil {
		book.logDBOnce(err)
	}
}

// knownApp answers with the app's current identity when there is one, else with
// the one that was verified last while its day lasts. A caller with such an
// identity waits at most knownWaitLimit for a lookup and the lookup goes on by
// itself; with none it waits as resolveApp does, and only a lookup that failed
// within the last knownRetryEvery is not begun again.
func (b *Broker) knownApp(ctx context.Context, appID string) (*resolvedApp, error) {
	maxAge := b.identityMaxAge()
	if maxAge <= 0 {
		return b.resolveApp(ctx, appID)
	}
	book := b.identityBook()
	now := b.Now()
	b.resolverMu.Lock()
	if b.resolverCache == nil {
		b.resolverCache = map[string]resolvedApp{}
	}
	if b.resolverCalls == nil {
		b.resolverCalls = map[string]*resolveCall{}
	}
	cached, cachedOK := b.resolverCache[appID]
	call, running := b.resolverCalls[appID]
	if cachedOK && cached.expiresAt.After(now) {
		if cached.expiresAt.Sub(now) < resolveBackgroundSlack && !running {
			b.startResolveLookupLocked(appID)
		}
		b.resolverMu.Unlock()
		rc := cached
		return &rc, nil
	}
	fresh := book.memoryIsFresh(appID, maxAge, now)
	if fresh {
		b.resolverMu.Unlock()
		return b.serveKnown(appID, now)
	}
	if !running && !book.coolingDown(appID, now) {
		call = b.startResolveLookupLocked(appID)
		running = true
	}
	b.resolverMu.Unlock()
	if !running {
		if err := book.lastFailedErr(appID); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s", errLookupTimedOut, appID)
	}
	return b.waitResolveCall(appID, call, resolveWaitLimit)
}

func (book *identityBook) memoryIsFresh(appID string, maxAge time.Duration, now time.Time) bool {
	book.mu.Lock()
	defer book.mu.Unlock()
	last, ok := book.apps[appID]
	return ok && now.Sub(last.verifiedAt) < maxAge
}

func (b *Broker) serveKnown(appID string, now time.Time) (*resolvedApp, error) {
	book := b.identityBook()
	book.mu.Lock()
	last, _ := book.apps[appID]
	book.mu.Unlock()
	served := resolvedApp{signer: last.signer, tlsPins: last.pins, expiresAt: last.verifiedAt.Add(b.identityMaxAge())}
	b.resolverMu.Lock()
	call, running := b.resolverCalls[appID]
	if !running && !book.coolingDown(appID, now) {
		call = b.startResolveLookupLocked(appID)
		running = true
	}
	b.resolverMu.Unlock()
	if !running {
		return &served, nil
	}
	timer := time.NewTimer(knownWaitLimit)
	defer timer.Stop()
	select {
	case <-call.done:
		if call.err != nil {
			if notVerifiedWord(call.err) {
				return nil, call.err
			}
			return &served, nil
		}
		res := call.resolved
		return &res, nil
	case <-timer.C:
		return &served, nil
	}
}

func notVerifiedWord(err error) bool { return errors.Is(err, ErrAppNotVerified) }

func (s *SQLiteStore) StoreAppIdentity(ctx context.Context, appID, signer string, pins []string, verifiedAt int64) error {
	raw, err := json.Marshal(pins)
	if err != nil {
		return err
	}
	s.queries.Add(1)
	_, err = s.db.ExecContext(ctx, `INSERT INTO app_identities (app_id, signer, tls_pins, verified_at) VALUES (?,?,?,?)
		ON CONFLICT(app_id) DO UPDATE SET signer=excluded.signer, tls_pins=excluded.tls_pins, verified_at=excluded.verified_at`,
		appID, signer, string(raw), verifiedAt)
	return err
}

func (s *SQLiteStore) DeleteAppIdentity(ctx context.Context, appID string) error {
	s.queries.Add(1)
	_, err := s.db.ExecContext(ctx, `DELETE FROM app_identities WHERE app_id = ?`, appID)
	return err
}

func (s *SQLiteStore) LoadAppIdentities(ctx context.Context) (map[string]storedIdentity, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT app_id, signer, tls_pins, verified_at FROM app_identities`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]storedIdentity{}
	for rows.Next() {
		var appID, signer, rawPins string
		var verifiedAt int64
		if err := rows.Scan(&appID, &signer, &rawPins, &verifiedAt); err != nil {
			return nil, err
		}
		pins := []string{}
		if err := json.Unmarshal([]byte(rawPins), &pins); err != nil {
			continue
		}
		out[appID] = storedIdentity{Signer: signer, Pins: pins, VerifiedAt: verifiedAt}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.queries.Add(1)
	return out, nil
}
