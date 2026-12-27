package acctbroker

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"
)

const lastKeyStoreEvery = 10 * time.Minute

type LastKey struct {
	Address     string
	AccountID   string
	PrincipalID string
	KeyID       string
	Role        string
	Usable      bool
	ExpiresAt   int64
	AskedAt     int64
}

type lastKeyStore interface {
	StoreLastKey(ctx context.Context, row LastKey) error
	DeleteLastKey(ctx context.Context, address string) error
	AllLastKeys(ctx context.Context) (map[string]LastKey, error)
	DeleteStaleLastKeys(ctx context.Context, askedBefore int64) error
}

// actionMayGoByStored says which user route goes by the answer a lookup stored
// for the caller's address: the reading and the ending of sandboxes and the way
// into one. Everything that begins or grants something needs a fresh answer.
func actionMayGoByStored(action string) bool {
	switch action {
	case "list", "get", "stop", "archive", "delete", "enter":
		return true
	}
	return false
}

// keyLookupLimitFor gives a hanging lookup only two seconds when the request may
// go by the stored answer of the address and that answer holds, the whole span
// of five otherwise.
func (b *Broker) keyLookupLimitFor(address string, mayGoByStored bool) time.Duration {
	if mayGoByStored {
		if _, _, ok := b.storedKeyAnswer(address); ok {
			return lastKeyWaitLimit
		}
	}
	return keyLookupLimit
}

func (s *SQLiteStore) AllLastKeys(ctx context.Context) (map[string]LastKey, error) {
	s.queries.Add(1)
	rows, err := s.db.QueryContext(ctx, `SELECT address, account_id, principal_id, key_id, role, usable, expires_at, asked_at FROM last_keys`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]LastKey{}
	for rows.Next() {
		var row LastKey
		var usable int
		if err := rows.Scan(&row.Address, &row.AccountID, &row.PrincipalID, &row.KeyID, &row.Role, &usable, &row.ExpiresAt, &row.AskedAt); err != nil {
			return nil, err
		}
		row.Usable = usable != 0
		out[row.Address] = row
	}
	return out, rows.Err()
}

// sandboxActionOf names what a request about one sandbox does with it, for the
// decision whether its caller may go by a stored answer about its key.
func sandboxActionOf(r *http.Request, start bool) string {
	if start {
		return "start"
	}
	switch r.Method {
	case http.MethodGet:
		return "get"
	case http.MethodDelete:
		return "delete"
	}
	if strings.HasSuffix(r.URL.Path, "/stop") {
		return "stop"
	}
	if strings.HasSuffix(r.URL.Path, "/archive") {
		return "archive"
	}
	return r.Method
}

// payingKeyFor is the account's key behind an address, or why it may not do what
// it asks for. asked is when the call that brought it began.
func (b *Broker) payingKeyFor(ctx context.Context, address, action string) (key Key, asked int64, refused *userRefusal) {
	key, asked, err := b.readKeyUsability(ctx, address, actionMayGoByStored(action))
	switch {
	case errors.Is(err, errKeyMarkUnwritten):
		return key, asked, internalError()
	case errors.Is(err, ErrKeyUnknown):
		return key, asked, &userRefusal{status: http.StatusForbidden, code: "unknown_key"}
	case err != nil:
		if actionMayGoByStored(action) {
			if stored, storedAsked, ok := b.storedKeyAnswer(address); ok {
				return stored, storedAsked, nil
			}
		}
		return key, asked, &userRefusal{status: http.StatusServiceUnavailable, code: "account_unavailable"}
	case !keyUsableNow(key, b.Now().Unix()):
		return key, asked, &userRefusal{status: http.StatusForbidden, code: "key_not_usable"}
	}
	return key, asked, nil
}

// storedKeyAnswer is the answer a lookup stored for an address, while it is not
// older than the account's day, its key is usable by it and by its expiry.
func (b *Broker) storedKeyAnswer(address string) (Key, int64, bool) {
	row, found := b.lastKeyOf(address)
	if !found {
		return Key{}, 0, false
	}
	now := b.Now().Unix()
	if now-row.AskedAt > b.accountStaleSecs() {
		return Key{}, 0, false
	}
	if !row.Usable {
		return Key{}, 0, false
	}
	if row.ExpiresAt != 0 && row.ExpiresAt <= now {
		return Key{}, 0, false
	}
	key := Key{AccountID: row.AccountID, PrincipalID: row.PrincipalID, KeyID: row.KeyID, Role: row.Role,
		Products: []string{"sandbox"}, ExpiresAt: row.ExpiresAt}
	return key, row.AskedAt, true
}

// keepLastKey writes what a lookup about an address answered: when something is
// new, or when the stored time is more than ten minutes old. An answer that was
// asked for earlier never replaces one that was asked for later.
func (b *Broker) keepLastKey(address string, key Key, begun int64) {
	st, ok := b.Store.(lastKeyStore)
	if !ok {
		return
	}
	now := b.Now()
	row := LastKey{Address: strings.ToLower(address), AccountID: key.AccountID, PrincipalID: key.PrincipalID, KeyID: key.KeyID,
		Role: key.Role, Usable: keyUsableNow(key, begun), ExpiresAt: key.ExpiresAt, AskedAt: begun}
	b.lastKeysMu.Lock()
	b.loadLastKeysLocked()
	stored, found := b.lastKeysRows[row.Address]
	lastWritten, written := b.lastKeysWritten[row.Address]
	b.lastKeysMu.Unlock()
	same := stored
	same.AskedAt = row.AskedAt
	if found && same == row && written && now.Sub(lastWritten) < lastKeyStoreEvery {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := st.StoreLastKey(ctx, row); err != nil {
		b.lastKeysFailed("written", err)
		return
	}
	b.lastKeysMu.Lock()
	defer b.lastKeysMu.Unlock()
	if later, ok := b.lastKeysRows[row.Address]; ok && later.AskedAt > row.AskedAt {
		return
	}
	b.lastKeysRows[row.Address] = row
	b.lastKeysWritten[row.Address] = now
}

func (b *Broker) lastKeyOf(address string) (LastKey, bool) {
	b.lastKeysMu.Lock()
	defer b.lastKeysMu.Unlock()
	b.loadLastKeysLocked()
	row, ok := b.lastKeysRows[strings.ToLower(address)]
	return row, ok
}

// loadLastKeysLocked reads the table into memory once. A read that fails is
// tried again by the next request.
func (b *Broker) loadLastKeysLocked() {
	if b.lastKeysRows == nil {
		b.lastKeysRows = map[string]LastKey{}
		b.lastKeysWritten = map[string]time.Time{}
	}
	st, ok := b.Store.(lastKeyStore)
	if b.lastKeysLoaded || !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := st.AllLastKeys(ctx)
	if err != nil {
		b.lastKeysFailed("read", err)
		return
	}
	b.lastKeysLoaded = true
	for address, row := range rows {
		if have, ok := b.lastKeysRows[address]; !ok || have.AskedAt < row.AskedAt {
			b.lastKeysRows[address] = row
		}
	}
}

func (b *Broker) lastKeysFailed(what string, err error) {
	b.lastKeysTold.Do(func() {
		zap.L().Warn("the last answers about keys could not be "+what, zap.Error(err))
	})
}

func (b *Broker) forgetLastKey(address string) {
	ads := strings.ToLower(address)
	b.lastKeysMu.Lock()
	b.loadLastKeysLocked()
	delete(b.lastKeysRows, ads)
	delete(b.lastKeysWritten, ads)
	b.lastKeysMu.Unlock()
	st, ok := b.Store.(lastKeyStore)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := st.DeleteLastKey(ctx, ads); err != nil {
		b.lastKeysFailed("removed", err)
	}
}

// dropStaleLastKeys removes the answers nobody may go by any more.
func (b *Broker) dropStaleLastKeys(ctx context.Context) error {
	st, ok := b.Store.(lastKeyStore)
	if !ok {
		return nil
	}
	askedBefore := b.Now().Unix() - b.accountStaleSecs()
	if err := st.DeleteStaleLastKeys(ctx, askedBefore); err != nil {
		return err
	}
	b.lastKeysMu.Lock()
	defer b.lastKeysMu.Unlock()
	for address, row := range b.lastKeysRows {
		if row.AskedAt < askedBefore {
			delete(b.lastKeysRows, address)
			delete(b.lastKeysWritten, address)
		}
	}
	return nil
}

func (s *SQLiteStore) StoreLastKey(ctx context.Context, row LastKey) error {
	s.queries.Add(1)
	_, err := s.db.ExecContext(ctx, `INSERT INTO last_keys
		(address, account_id, principal_id, key_id, role, usable, expires_at, asked_at) VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(address) DO UPDATE SET account_id=excluded.account_id, principal_id=excluded.principal_id,
		key_id=excluded.key_id, role=excluded.role, usable=excluded.usable,
		expires_at=excluded.expires_at, asked_at=excluded.asked_at
		WHERE excluded.asked_at >= last_keys.asked_at`,
		row.Address, row.AccountID, row.PrincipalID, row.KeyID, row.Role, row.Usable, row.ExpiresAt, row.AskedAt)
	return err
}

func (s *SQLiteStore) DeleteLastKey(ctx context.Context, address string) error {
	s.queries.Add(1)
	_, err := s.db.ExecContext(ctx, `DELETE FROM last_keys WHERE address = ?`, address)
	return err
}

func (s *SQLiteStore) DeleteStaleLastKeys(ctx context.Context, askedBefore int64) error {
	s.queries.Add(1)
	_, err := s.db.ExecContext(ctx, `DELETE FROM last_keys WHERE asked_at < ?`, askedBefore)
	return err
}
