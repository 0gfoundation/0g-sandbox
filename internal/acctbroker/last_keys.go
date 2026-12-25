package acctbroker

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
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
	LastKeyByAddress(ctx context.Context, address string) (LastKey, bool, error)
	AllLastKeys(ctx context.Context) (map[string]LastKey, bool)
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

// keyLookupLimitFor gives a hanging lookup only two seconds while the stored
// answer of the address holds, the whole span of five otherwise.
func keyLookupLimitFor(b *Broker, address string) time.Duration {
	if _, _, ok := b.storedKeyAnswer(context.Background(), address); ok {
		return lastKeyWaitLimit
	}
	return keyLookupLimit
}

func (s *SQLiteStore) AllLastKeys(ctx context.Context) (map[string]LastKey, bool) {
	s.queries.Add(1)
	rows, err := s.db.QueryContext(ctx, `SELECT address, account_id, principal_id, key_id, role, usable, expires_at, asked_at FROM last_keys`)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	out := map[string]LastKey{}
	for rows.Next() {
		var row LastKey
		var usable int
		if err := rows.Scan(&row.Address, &row.AccountID, &row.PrincipalID, &row.KeyID, &row.Role, &usable, &row.ExpiresAt, &row.AskedAt); err != nil {
			return nil, false
		}
		row.Usable = usable != 0
		out[row.Address] = row
	}
	return out, true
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

func (b *Broker) payingKeyFor(ctx context.Context, address, action string) (key Key, asked int64, refused *userRefusal) {
	key, asked, err := b.readKeyUsability(ctx, address, actionMayGoByStored(action))
	switch {
	case errors.Is(err, errKeyMarkUnwritten):
		return key, asked, internalError()
	case errors.Is(err, ErrKeyUnknown):
		return key, asked, &userRefusal{status: http.StatusForbidden, code: "unknown_key"}
	case err != nil:
		if stored, storedAsked, ok := b.storedKeyAnswer(ctx, address); ok && actionMayGoByStored(action) {
			return stored, storedAsked, nil
		}
		return key, asked, &userRefusal{status: http.StatusServiceUnavailable, code: "account_unavailable"}
	case !keyUsableNow(key, b.Now().Unix()):
		return key, asked, &userRefusal{status: http.StatusForbidden, code: "key_not_usable"}
	}
	return key, asked, nil
}

func (b *Broker) payingKey(ctx context.Context, address string) (Key, int64, *userRefusal) {
	return b.payingKeyFor(ctx, address, "")
}

// storedKeyAnswer is the answer a lookup stored for an address, while it is not
// older than the account's day, its key is usable by it and by its expiry.
func (b *Broker) storedKeyAnswer(ctx context.Context, address string) (Key, int64, bool) {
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
	if b.lastKeysRows == nil {
		b.lastKeysRows = map[string]LastKey{}
	}
	if b.lastKeysWritten == nil {
		b.lastKeysWritten = map[string]time.Time{}
	}
	stored, found := b.lastKeysRows[row.Address]
	lastWritten, written := b.lastKeysWritten[row.Address]
	b.lastKeysMu.Unlock()
	same := found && stored.AccountID == row.AccountID && stored.PrincipalID == row.PrincipalID &&
		stored.KeyID == row.KeyID && stored.Role == row.Role && stored.Usable == row.Usable &&
		stored.ExpiresAt == row.ExpiresAt
	if same && written && now.Sub(lastWritten) < lastKeyStoreEvery {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := st.StoreLastKey(ctx, row); err != nil {
		return
	}
	b.lastKeysMu.Lock()
	b.lastKeysRows[row.Address] = row
	b.lastKeysWritten[row.Address] = now
	b.lastKeysMu.Unlock()
}

func (b *Broker) lastKeyOf(address string) (LastKey, bool) {
	b.lastKeysOnce.Do(b.loadLastKeys)
	ads := strings.ToLower(address)
	b.lastKeysMu.Lock()
	defer b.lastKeysMu.Unlock()
	row, ok := b.lastKeysRows[ads]
	return row, ok
}

func (b *Broker) loadLastKeys() {
	st, ok := b.Store.(lastKeyStore)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, ok := st.AllLastKeys(ctx)
	if !ok {
		return
	}
	b.lastKeysRows = rows
}

func (b *Broker) forgetLastKey(address string) {
	ads := strings.ToLower(address)
	b.lastKeysMu.Lock()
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
		return
	}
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

func (s *SQLiteStore) LastKeyByAddress(ctx context.Context, address string) (LastKey, bool, error) {
	s.queries.Add(1)
	var row LastKey
	var usable int
	err := s.db.QueryRowContext(ctx, `SELECT address, account_id, principal_id, key_id, role, usable, expires_at, asked_at
		FROM last_keys WHERE address = ?`, address).Scan(&row.Address, &row.AccountID, &row.PrincipalID, &row.KeyID,
		&row.Role, &usable, &row.ExpiresAt, &row.AskedAt)
	if err != nil {
		return LastKey{}, false, nil
	}
	row.Usable = usable != 0
	return row, true, nil
}

func (s *SQLiteStore) DeleteStaleLastKeys(ctx context.Context, askedBefore int64) error {
	s.queries.Add(1)
	_, err := s.db.ExecContext(ctx, `DELETE FROM last_keys WHERE asked_at < ?`, askedBefore)
	return err
}
