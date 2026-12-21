package acctbroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	appauth "github.com/0gfoundation/0g-sandbox/internal/appauth"

	_ "modernc.org/sqlite"
)

var (
	ErrUniqueViolation = errors.New("acctbroker: unique constraint violation")
	ErrBackwardState   = errors.New("acctbroker: order state moves only forward")
	ErrNotFound        = errors.New("acctbroker: not found")
)

type SQLiteStore struct {
	db      *sql.DB
	queries atomic.Int64
}

func OpenSQLite(path string) (*SQLiteStore, error) {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &SQLiteStore{db: db}, nil
}

func (s *SQLiteStore) Close() error { return s.db.Close() }

func (s *SQLiteStore) QueryCountReset()  { s.queries.Store(0) }
func (s *SQLiteStore) QueryCount() int64 { return s.queries.Load() }

func (s *SQLiteStore) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	s.queries.Add(1)
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil && strings.Contains(err.Error(), "constraint") {
		return res, fmt.Errorf("%w: %v", ErrUniqueViolation, err)
	}
	return res, err
}

func (s *SQLiteStore) query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	s.queries.Add(1)
	return s.db.QueryContext(ctx, query, args...)
}

var migrations = []string{
	`CREATE TABLE IF NOT EXISTS listings (
		app_id TEXT PRIMARY KEY,
		url TEXT NOT NULL,
		registry TEXT NOT NULL,
		payout TEXT NOT NULL DEFAULT '',
		chain_id INTEGER NOT NULL,
		owner TEXT NOT NULL,
		nonce TEXT NOT NULL,
		expires_at INTEGER NOT NULL,
		state TEXT NOT NULL,
		cpu_ksec_micros INTEGER NOT NULL DEFAULT 0,
		mem_gb_ksec_micros INTEGER NOT NULL DEFAULT 0,
		disk_gb_kmin_micros INTEGER NOT NULL DEFAULT 0,
		sealed_only INTEGER NOT NULL DEFAULT 0,
		broker_app_id TEXT NOT NULL DEFAULT '',
		first_listed_at INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS listing_nonces (
		nonce TEXT PRIMARY KEY,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS orders (
		id TEXT PRIMARY KEY,
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL DEFAULT '',
		account_id TEXT NOT NULL,
		principal_id TEXT NOT NULL,
		key_id TEXT NOT NULL DEFAULT '',
		cpu INTEGER NOT NULL DEFAULT 0,
		mem_gb INTEGER NOT NULL DEFAULT 0,
		disk_gb INTEGER NOT NULL DEFAULT 0,
		cpu_ksec_micros INTEGER NOT NULL DEFAULT 0,
		mem_gb_ksec_micros INTEGER NOT NULL DEFAULT 0,
		disk_gb_kmin_micros INTEGER NOT NULL DEFAULT 0,
		state TEXT NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		opened_at INTEGER NOT NULL DEFAULT 0,
		closed_at INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS orders_provider_sandbox ON orders(provider_app_id, sandbox_id) WHERE sandbox_id != ''`,
	`CREATE TABLE IF NOT EXISTS usage_windows (
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL,
		window_start INTEGER NOT NULL,
		item_json BLOB NOT NULL,
		amounts_json BLOB NOT NULL,
		answer_json BLOB NOT NULL,
		account_items BLOB NOT NULL DEFAULT '[]',
		sent_at INTEGER NOT NULL DEFAULT 0,
		attempts INTEGER NOT NULL DEFAULT 0,
		received_at INTEGER NOT NULL,
		PRIMARY KEY (provider_app_id, sandbox_id, window_start)
	)`,
	`CREATE TABLE IF NOT EXISTS account_outbox (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL,
		window_start INTEGER NOT NULL,
		items_json BLOB NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		sent_at INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		UNIQUE (provider_app_id, sandbox_id, window_start)
	)`,
	`CREATE TABLE IF NOT EXISTS account_states (
		account_id TEXT PRIMARY KEY,
		stopped INTEGER NOT NULL DEFAULT 0,
		reason TEXT NOT NULL DEFAULT ''
	)`,
}

func (s *SQLiteStore) Migrate() error {
	for _, m := range migrations {
		if _, err := s.db.Exec(m); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	s.QueryCountReset()
	return nil
}

func (s *SQLiteStore) UpsertListing(ctx context.Context, l *Listing) error {
	_, err := s.exec(ctx, `INSERT INTO listings
		(app_id,url,registry,payout,chain_id,owner,nonce,expires_at,state,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,sealed_only,broker_app_id,first_listed_at,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(app_id) DO UPDATE SET
		url=excluded.url, registry=excluded.registry, payout=excluded.payout,
		chain_id=excluded.chain_id, owner=excluded.owner, nonce=excluded.nonce,
		expires_at=excluded.expires_at, state=excluded.state,
		cpu_ksec_micros=excluded.cpu_ksec_micros,
		mem_gb_ksec_micros=excluded.mem_gb_ksec_micros,
		disk_gb_kmin_micros=excluded.disk_gb_kmin_micros,
		sealed_only=excluded.sealed_only, broker_app_id=excluded.broker_app_id,
		first_listed_at=excluded.first_listed_at,
		updated_at=excluded.updated_at`,
		l.AppID, l.URL, l.Registry, l.Payout, l.ChainID, l.Owner, l.Nonce, l.ExpiresAt, string(l.State),
		l.Rate.CPUKSecMicros, l.Rate.MemGBKSecMicros, l.Rate.DiskGBKMinMicros,
		boolInt(l.SealedOnly), l.BrokerAppID, l.FirstListedAt, l.CreatedAt, l.UpdatedAt)
	return err
}

func (s *SQLiteStore) SetListingState(ctx context.Context, appID string, state ListingState) error {
	_, err := s.exec(ctx, `UPDATE listings SET state=?, updated_at=strftime('%s','now') WHERE app_id=?`, string(state), appID)
	return err
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func (s *SQLiteStore) scanListing(row interface{ Scan(...any) error }) (*Listing, error) {
	l := &Listing{}
	var sealed int64
	err := row.Scan(&l.AppID, &l.URL, &l.Registry, &l.Payout, &l.ChainID, &l.Owner, &l.Nonce, &l.ExpiresAt, &l.State,
		&l.Rate.CPUKSecMicros, &l.Rate.MemGBKSecMicros, &l.Rate.DiskGBKMinMicros,
		&sealed, &l.BrokerAppID, &l.FirstListedAt, &l.CreatedAt, &l.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	l.SealedOnly = sealed != 0
	return l, nil
}

const listingCols = `app_id,url,registry,payout,chain_id,owner,nonce,expires_at,state,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,sealed_only,broker_app_id,first_listed_at,created_at,updated_at`

func (s *SQLiteStore) GetListing(ctx context.Context, appID string) (*Listing, error) {
	rows, err := s.query(ctx, `SELECT `+listingCols+` FROM listings WHERE app_id=?`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	return s.scanListing(rows)
}

func (s *SQLiteStore) ListListings(ctx context.Context) ([]Listing, error) {
	rows, err := s.query(ctx, `SELECT `+listingCols+` FROM listings ORDER BY app_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Listing
	for rows.Next() {
		l, err := s.scanListing(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ConsumeListingNonce(ctx context.Context, nonce string, expiresAt int64) (bool, error) {
	_, err := s.exec(ctx, `INSERT INTO listing_nonces(nonce, expires_at) VALUES (?,?)`, nonce, expiresAt)
	if errors.Is(err, ErrUniqueViolation) {
		return false, nil
	}
	if _, err := s.exec(ctx, `DELETE FROM listing_nonces WHERE expires_at < strftime('%s','now')`); err != nil {
		return false, err
	}
	return true, nil
}

const orderCols = `id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at`

func scanOrder(row interface{ Scan(...any) error }) (*Order, error) {
	o := &Order{}
	err := row.Scan(&o.ID, &o.ProviderAppID, &o.SandboxID, &o.AccountID, &o.PrincipalID, &o.KeyID,
		&o.CPU, &o.MemGB, &o.DiskGB,
		&o.Rate.CPUKSecMicros, &o.Rate.MemGBKSecMicros, &o.Rate.DiskGBKMinMicros,
		&o.State, &o.CreatedAt, &o.UpdatedAt, &o.OpenedAt, &o.ClosedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return o, nil
}

func (s *SQLiteStore) CreateOrder(ctx context.Context, o *Order) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO orders
		(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.ID, o.ProviderAppID, o.SandboxID, o.AccountID, o.PrincipalID, o.KeyID, o.CPU, o.MemGB, o.DiskGB,
		o.Rate.CPUKSecMicros, o.Rate.MemGBKSecMicros, o.Rate.DiskGBKMinMicros,
		string(o.State), o.CreatedAt, o.UpdatedAt); err != nil {
		return wrapUnique(err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

func wrapUnique(err error) error {
	if err != nil && strings.Contains(err.Error(), "constraint") {
		return fmt.Errorf("%w: %v", ErrUniqueViolation, err)
	}
	return err
}

func (s *SQLiteStore) SetOrderOpen(ctx context.Context, id string, sandboxID string, cpu, memGB, diskGB int64, rate appauth.Rate) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	updated, err := func() (bool, error) {
		res, err := tx.ExecContext(ctx, `UPDATE orders SET state=?, sandbox_id=?, cpu=?, mem_gb=?, disk_gb=?,
			cpu_ksec_micros=?, mem_gb_ksec_micros=?, disk_gb_kmin_micros=?,
			opened_at=strftime('%s','now'), updated_at=strftime('%s','now')
			WHERE id=? AND state=?`,
			string(OrderOpen), sandboxID, cpu, memGB, diskGB,
			rate.CPUKSecMicros, rate.MemGBKSecMicros, rate.DiskGBKMinMicros, id, string(OrderPlacing))
		if err != nil {
			return false, wrapUnique(err)
		}
		n, err := res.RowsAffected()
		return n == 1, err
	}()
	if err != nil {
		return err
	}
	if !updated {
		return ErrBackwardState
	}
	return tx.Commit()
}

func (s *SQLiteStore) GetOrder(ctx context.Context, id string) (*Order, error) {
	rows, err := s.query(ctx, `SELECT `+orderCols+` FROM orders WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	return scanOrder(rows)
}

func (s *SQLiteStore) FindOrderBySandbox(ctx context.Context, providerAppID, sandboxID string) (*Order, error) {
	rows, err := s.query(ctx, `SELECT `+orderCols+` FROM orders WHERE provider_app_id=? AND sandbox_id=?`, providerAppID, sandboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	return scanOrder(rows)
}

func (s *SQLiteStore) ListOrdersByAccount(ctx context.Context, accountID string) ([]Order, error) {
	rows, err := s.query(ctx, `SELECT `+orderCols+` FROM orders WHERE account_id=? ORDER BY created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) InsertUsageWindow(ctx context.Context, providerAppID string, sandboxID string, windowStart int64, itemBytes, amountsBytes, answer []byte, accountItems []AccountItem) error {
	itemsJSON, err := json.Marshal(accountItems)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,amounts_json,answer_json,account_items,received_at)
		VALUES (?,?,?,?,?,?,?,strftime('%s','now'))`,
		providerAppID, sandboxID, windowStart, itemBytes, amountsBytes, answer, itemsJSON); err != nil {
		return wrapUnique(err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,items_json,created_at)
		VALUES (?,?,?,?,strftime('%s','now'))`,
		providerAppID, sandboxID, windowStart, itemsJSON); err != nil {
		return wrapUnique(err)
	}
	return tx.Commit()
}

func (s *SQLiteStore) PendingOutbox(ctx context.Context, limit int) ([]OutboxEntry, error) {
	rows, err := s.query(ctx, `SELECT seq,provider_app_id,sandbox_id,window_start,items_json,attempts
		FROM account_outbox WHERE sent_at=0 ORDER BY seq LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxEntry
	for rows.Next() {
		e := OutboxEntry{}
		var itemsJSON []byte
		if err := rows.Scan(&e.Seq, &e.ProviderAppID, &e.SandboxID, &e.WindowStart, &itemsJSON, &e.Attempts); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(itemsJSON, &e.Items); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) MarkOutboxSent(ctx context.Context, seqs []int64) error {
	if len(seqs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ph := make([]string, len(seqs))
	args := make([]any, len(seqs))
	for i, v := range seqs {
		ph[i] = "?"
		args[i] = v
	}
	if _, err := tx.ExecContext(ctx, `UPDATE account_outbox SET sent_at=strftime('%s','now') WHERE seq IN (`+strings.Join(ph, ",")+`)`, args...); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) SetAccountStopped(ctx context.Context, accountID string, stopped bool, reason string) error {
	_, err := s.exec(ctx, `INSERT INTO account_states(account_id,stopped,reason) VALUES (?,?,?)
		ON CONFLICT(account_id) DO UPDATE SET stopped=excluded.stopped, reason=excluded.reason`,
		accountID, boolInt(stopped), reason)
	return err
}

func (s *SQLiteStore) IsAccountStopped(ctx context.Context, accountID string) (bool, string, error) {
	rows, err := s.query(ctx, `SELECT stopped, reason FROM account_states WHERE account_id=?`, accountID)
	if err != nil {
		return false, "", err
	}
	defer rows.Close()
	if !rows.Next() {
		return false, "", nil
	}
	var stopped int64
	var reason string
	if err := rows.Scan(&stopped, &reason); err != nil {
		return false, "", err
	}
	return stopped != 0, reason, nil
}

func (s *SQLiteStore) SetOrderForward(ctx context.Context, id string, state OrderState, now int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current string
	err = tx.QueryRowContext(ctx, `SELECT state FROM orders WHERE id=?`, id).Scan(&current)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if !StateMovesForward(OrderState(current), state) {
		return ErrBackwardState
	}
	q := `UPDATE orders SET state=?, updated_at=?`
	args := []any{string(state), now}
	if state == OrderClosed || state == OrderAbandoned {
		q += `, closed_at=?`
		args = append(args, now)
	}
	q += ` WHERE id=? AND state=?`
	args = append(args, id, current)
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return wrapUnique(err)
	}
	return tx.Commit()
}
