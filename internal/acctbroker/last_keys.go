package acctbroker

import (
	"context"
	"errors"
	"hash/fnv"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	lastKeyStoreEvery = 10 * time.Minute
	// nobodyKeptFor is longer than a call to the account service takes: an answer to a call from before the word that
	// nobody is there, or from before the feed named something, comes in within it.
	nobodyKeptFor = 2 * time.Minute
	// unreadUserCounts is how long a wallet's user counts by the last answer when the pass does not read the wallet.
	unreadUserCounts = 10 * time.Minute
)

// LastKey is the last answer about a wallet: the key registered at its address or, in the row walletRow names, who
// signs in with it. KeyID is empty when that is nobody.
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

// heardKey is such an answer in the memory of the broker.
type heardKey struct {
	LastKey
	call    int64     // the number of the call it answers, 0 when the database had it
	cursor  int64     // of the feed, read before the answer
	written time.Time // when the database took it, zero while it has not
}

// nothingHeard is what is left of an answer once the feed has named its key: any other answer counts after it.
func nothingHeard(row string, at int64) heardKey {
	return heardKey{LastKey: LastKey{Address: row, AskedAt: at}}
}

// feedWord is when the feed named something: the number that a call would have had then, and the time.
type feedWord struct{ call, at int64 }

type lastKeyStore interface {
	StoreLastKey(ctx context.Context, row LastKey) error
	StoreWalletUser(ctx context.Context, address string, user LastKey, cursor, now int64) error
	AllLastKeys(ctx context.Context) (map[string]LastKey, error)
	DeleteStaleLastKeys(ctx context.Context, askedBefore int64) error
	WalletsAnswered(ctx context.Context) (bool, error)
	SetWalletsAnswered(ctx context.Context) error
}

// walletRow names the row about who signs in with a wallet.
func walletRow(address string) string { return walletKeyPrefix + strings.ToLower(address) }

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

// storedKeyAnswer is who pays for what a wallet signs by the last answers about it, for as long as they count. The key
// registered at its address comes first, as it does when the account service is asked.
func (b *Broker) storedKeyAnswer(address string) (Key, int64, bool) {
	if key := b.lastKeyOf(address); key.counts(b.Now().Unix(), b.accountStaleSecs()) {
		return key.key(), key.AskedAt, true
	}
	if user, ok := b.lastUserOf(address); ok {
		return user.key(), user.AskedAt, true
	}
	return Key{}, 0, false
}

// lastUserOf is who signs in with a wallet by the last answer, while that counts: for the account's day when a sandbox
// is open that the wallet ordered, because the pass reads it again and again then, otherwise not for long. No event
// tells that a wallet has another user.
func (b *Broker) lastUserOf(address string) (LastKey, bool) {
	user, now := b.lastKeyOf(walletRow(address)), b.Now().Unix()
	if !user.counts(now, b.accountStaleSecs()) {
		return LastKey{}, false
	}
	if now-user.AskedAt <= int64(unreadUserCounts/time.Second) {
		return user, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	orders, err := b.Store.OpenOrdersOfWallet(ctx, address)
	if err != nil {
		b.lastKeysFailed("read", err)
		return LastKey{}, false
	}
	return user, len(orders) > 0
}

func (r LastKey) counts(now, stale int64) bool {
	return r.KeyID != "" && r.Usable && now-r.AskedAt <= stale && (r.ExpiresAt == 0 || r.ExpiresAt > now)
}

func (r LastKey) key() Key {
	key := Key{AccountID: r.AccountID, PrincipalID: r.PrincipalID, KeyID: r.KeyID, Role: r.Role, ExpiresAt: r.ExpiresAt, Suspended: !r.Usable}
	if r.Usable {
		key.Products = []string{"sandbox"}
	}
	return key
}

// hear takes in what a call answered about a row of the last answers. Of two answers the one to the later call counts,
// whichever comes in first: when this is not it, that one is returned. What was heard counts from here on, whether the
// database takes it or not; the next answer and the pass try again to write it. An answer about a key that the feed has
// named since the call began is kept as none. write: though the database has the same.
func (b *Broker) hear(row string, key Key, call, begun int64, write bool) (later *heardKey, err error) {
	turn := b.turnOf(row)
	turn.Lock()
	defer turn.Unlock()
	word := heardKey{call: call, cursor: key.Cursor, LastKey: LastKey{Address: row, AccountID: key.AccountID, PrincipalID: key.PrincipalID,
		KeyID: key.KeyID, Role: key.Role, Usable: keyUsableNow(key, begun), ExpiresAt: key.ExpiresAt, AskedAt: begun}}
	b.lastKeysMu.Lock()
	b.loadLastKeysLocked()
	last, found := b.lastKeysRows[row]
	if last.call > call {
		b.lastKeysMu.Unlock()
		return &last, nil
	}
	if b.namedSinceLocked(word) {
		word = nothingHeard(row, begun)
	}
	same := last.LastKey
	same.AskedAt = begun
	if found && same == word.LastKey && b.Now().Sub(last.written) < lastKeyStoreEvery && !write {
		word.written = last.written
	}
	b.lastKeysRows[row] = word
	b.lastKeysMu.Unlock()
	if !word.written.IsZero() {
		return nil, nil
	}
	return nil, b.writeHeard(word)
}

// turnOf is held from the moment a word is heard until it is written: the words about one row go into the database one
// after the other.
func (b *Broker) turnOf(row string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(row))
	return &b.lastKeysTurn[h.Sum32()%uint32(len(b.lastKeysTurn))]
}

// writeHeard is called by whoever has the turn of the row.
func (b *Broker) writeHeard(word heardKey) error {
	st, ok := b.Store.(lastKeyStore)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	now := b.Now()
	var err error
	if address, ofWallet := strings.CutPrefix(word.Address, walletKeyPrefix); ofWallet {
		err = st.StoreWalletUser(ctx, address, word.LastKey, word.cursor, now.Unix())
	} else {
		err = st.StoreLastKey(ctx, word.LastKey)
	}
	if err != nil {
		b.lastKeysFailed("written", err)
		return err
	}
	b.lastKeysMu.Lock()
	defer b.lastKeysMu.Unlock()
	if b.lastKeysRows[word.Address] == word {
		word.written = now
		b.lastKeysRows[word.Address] = word
	}
	return nil
}

// rememberWalletsAnswered keeps over a restart that the account service has said who signs in with a wallet. It is false
// when that has to be tried again.
func (b *Broker) rememberWalletsAnswered() bool {
	st, ok := b.Store.(lastKeyStore)
	if !ok {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := st.SetWalletsAnswered(ctx)
	if err != nil {
		b.lastKeysFailed("written", err)
	}
	return err == nil
}

// walletsWereAnswered: once the account service has said who signs in with a wallet, its silence is a failure that
// passes, and nobody is told that no account stands behind their wallet.
func (b *Broker) walletsWereAnswered() bool {
	st, ok := b.Store.(lastKeyStore)
	if b.walletsAnswered.Load() || !ok {
		return b.walletsAnswered.Load()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	answered, err := st.WalletsAnswered(ctx)
	if err != nil {
		b.lastKeysFailed("read", err)
		return true
	}
	if answered {
		b.walletsAnswered.Store(true)
	}
	return answered
}

// forgetNamed forgets the last answers about registered keys that the feed names: a key, its principal or its account is
// not as it was, and any may be when the feed has lost its place. The payers of open orders are read again at once, any
// other key when somebody signs with it. An error says that the database may still have one: the feed has to say it again.
func (b *Broker) forgetNamed(events []AccountEvent, lost bool) error {
	var names []string
	if lost {
		names = append(names, "")
	}
	for _, ev := range events {
		if id := map[string]string{"key": ev.KeyID, "principal": ev.PrincipalID, "account": ev.AccountID}[ev.Type]; id != "" {
			names = append(names, ev.Type+"/"+id)
		}
	}
	if len(names) == 0 {
		return nil
	}
	b.lastKeysMu.Lock()
	unread := b.loadLastKeysLocked()
	if b.lastKeysNamed == nil {
		b.lastKeysNamed = map[string]feedWord{}
	}
	now := feedWord{call: b.accountCalls.Add(1), at: b.Now().Unix()}
	for _, name := range names {
		b.lastKeysNamed[name] = now
	}
	for row, word := range b.lastKeysRows {
		if b.namedSinceLocked(word) {
			b.lastKeysRows[row] = nothingHeard(row, now.at)
		}
	}
	b.lastKeysMu.Unlock()
	if unread != nil {
		return unread
	}
	return b.writeMissing()
}

// namedSinceLocked: since the call that brought an answer about a registered key began, the feed has named that key, its
// principal or its account, or has lost its place.
func (b *Broker) namedSinceLocked(word heardKey) bool {
	if word.KeyID == "" || IsWalletKeyID(word.KeyID) {
		return false
	}
	return slices.ContainsFunc([]string{"", "key/" + word.KeyID, "principal/" + word.PrincipalID, "account/" + word.AccountID},
		func(name string) bool { return b.lastKeysNamed[name].call > word.call })
}

// tidyLastKeys writes what the database has not taken yet, and forgets that nobody was somewhere, and what the feed
// named, once no answer to an earlier call can come in any more.
func (b *Broker) tidyLastKeys() {
	now := b.Now().Unix()
	over := func(at int64) bool { return now-at > int64(nobodyKeptFor/time.Second) }
	b.lastKeysMu.Lock()
	maps.DeleteFunc(b.lastKeysRows, func(_ string, word heardKey) bool {
		return word.KeyID == "" && !word.written.IsZero() && over(word.AskedAt)
	})
	maps.DeleteFunc(b.lastKeysNamed, func(_ string, named feedWord) bool { return over(named.at) })
	b.lastKeysMu.Unlock()
	b.writeMissing()
}

// writeMissing writes what the database has not taken yet, until it refuses one.
func (b *Broker) writeMissing() error {
	var missing []string
	b.lastKeysMu.Lock()
	for row, word := range b.lastKeysRows {
		if word.written.IsZero() {
			missing = append(missing, row)
		}
	}
	b.lastKeysMu.Unlock()
	for _, row := range missing {
		if err := b.writeRow(row); err != nil {
			return err
		}
	}
	return nil
}

func (b *Broker) writeRow(row string) error {
	turn := b.turnOf(row)
	turn.Lock()
	defer turn.Unlock()
	b.lastKeysMu.Lock()
	word, ok := b.lastKeysRows[row]
	b.lastKeysMu.Unlock()
	if !ok || !word.written.IsZero() {
		return nil
	}
	return b.writeHeard(word)
}

// lastKeyOf is the last answer of a row, however old it is.
func (b *Broker) lastKeyOf(row string) LastKey {
	b.lastKeysMu.Lock()
	defer b.lastKeysMu.Unlock()
	b.loadLastKeysLocked()
	return b.lastKeysRows[strings.ToLower(row)].LastKey
}

// loadLastKeysLocked reads the table into memory once. A read that fails is
// tried again by the next request.
func (b *Broker) loadLastKeysLocked() error {
	if b.lastKeysRows == nil {
		b.lastKeysRows = map[string]heardKey{}
	}
	st, ok := b.Store.(lastKeyStore)
	if b.lastKeysLoaded || !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := st.AllLastKeys(ctx)
	if err != nil {
		b.lastKeysFailed("read", err)
		return err
	}
	b.lastKeysLoaded = true
	for address, row := range rows {
		if _, heard := b.lastKeysRows[address]; !heard {
			b.lastKeysRows[address] = heardKey{LastKey: row, written: time.Unix(row.AskedAt, 0)}
		}
	}
	return nil
}

func (b *Broker) lastKeysFailed(what string, err error) {
	b.lastKeysTold.Do(func() {
		zap.L().Warn("the last answers about keys could not be "+what, zap.Error(err))
	})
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
		if row.AskedAt < askedBefore && !row.written.IsZero() {
			delete(b.lastKeysRows, address)
		}
	}
	return nil
}

func (s *SQLiteStore) StoreLastKey(ctx context.Context, row LastKey) error {
	return s.storeLastKey(ctx, s.db, row)
}

func (s *SQLiteStore) storeLastKey(ctx context.Context, q sqlExecer, row LastKey) error {
	s.queries.Add(1)
	if row.KeyID == "" {
		_, err := q.ExecContext(ctx, `DELETE FROM last_keys WHERE address=?`, row.Address)
		return err
	}
	_, err := q.ExecContext(ctx, `INSERT INTO last_keys
		(address, account_id, principal_id, key_id, role, usable, expires_at, asked_at) VALUES (?,?,?,?,?,?,?,?)
		ON CONFLICT(address) DO UPDATE SET account_id=excluded.account_id, principal_id=excluded.principal_id,
		key_id=excluded.key_id, role=excluded.role, usable=excluded.usable,
		expires_at=excluded.expires_at, asked_at=excluded.asked_at`,
		row.Address, row.AccountID, row.PrincipalID, row.KeyID, row.Role, row.Usable, row.ExpiresAt, row.AskedAt)
	return err
}

// StoreWalletUser writes who signs in with a wallet now, and at once what follows for all who ever paid for what the
// wallet ordered without being a key: whoever signs in with it now may, none of the others does any longer.
func (s *SQLiteStore) StoreWalletUser(ctx context.Context, address string, user LastKey, cursor, now int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.storeLastKey(ctx, tx, user); err != nil {
		return err
	}
	s.queries.Add(1)
	if _, err := tx.ExecContext(ctx, `UPDATE key_states SET usable=(key_id=?1), expires_at=0, refreshed_at=?2, written_at=?3, cursor=?4,
		marked_at=CASE WHEN ?2 >= marked_at THEN 0 ELSE marked_at END
		WHERE key_id IN (SELECT key_id FROM orders WHERE key_address=?5 AND key_address != '' AND state IN (?6,?7) AND substr(key_id,1,?8)=?9)`,
		user.KeyID, user.AskedAt, now, cursor, strings.ToLower(address), string(OrderPlacing), string(OrderOpen),
		len(walletKeyPrefix), walletKeyPrefix); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) WalletsAnswered(ctx context.Context) (bool, error) {
	s.queries.Add(1)
	var answered bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM feed_state WHERE id=1 AND wallets_answered=1)`).Scan(&answered)
	return answered, err
}

func (s *SQLiteStore) SetWalletsAnswered(ctx context.Context) error {
	s.queries.Add(1)
	_, err := s.db.ExecContext(ctx, `INSERT INTO feed_state(id,cursor,wallets_answered) VALUES (1,'',1)
		ON CONFLICT(id) DO UPDATE SET wallets_answered=1`)
	return err
}

func (s *SQLiteStore) DeleteStaleLastKeys(ctx context.Context, askedBefore int64) error {
	s.queries.Add(1)
	_, err := s.db.ExecContext(ctx, `DELETE FROM last_keys WHERE asked_at < ?`, askedBefore)
	return err
}
