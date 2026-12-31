package acctbroker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	appauth "github.com/0gfoundation/0g-sandbox/internal/appauth"
	"go.uber.org/zap"

	_ "modernc.org/sqlite"
)

var (
	ErrUniqueViolation = errors.New("acctbroker: unique constraint violation")
	ErrBackwardState   = errors.New("acctbroker: order state moves only forward")
	ErrNotFound        = errors.New("acctbroker: not found")
	ErrNoGrant         = errors.New("acctbroker: no live grant allows this")
	ErrStoppedSince    = errors.New("acctbroker: a stop came in after this start")
	ErrKeyUnusable     = errors.New("acctbroker: the key may not be used")
)

type SandboxTakenError struct{ OrderID string }

func (e SandboxTakenError) Error() string {
	return "acctbroker: sandbox id is held by order " + e.OrderID
}

type SQLiteStore struct {
	db        *sql.DB
	queries   atomic.Int64
	cleanHook func() error

	startsMu sync.Mutex
	starts   map[string]string // by order, the key that pays again when the start under way is refused
}

const outboxSentKeepSecs = 3 * 86400

var (
	cleanBatchRows  = 500
	cleanPassBudget = 2 * time.Second
)

const oldWindowsQuery = `SELECT w.sandbox_id, w.window_start, w.account_items, w.charged, w.refused_items, w.taken_items
	FROM usage_windows AS w INDEXED BY usage_windows_cleanable
	WHERE w.provider_app_id=? AND w.window_start<? AND w.item_closed=0
	AND NOT EXISTS (SELECT 1 FROM account_outbox p WHERE p.provider_app_id=w.provider_app_id
		AND p.sandbox_id=w.sandbox_id AND p.window_start=w.window_start AND p.sent_at=0 AND p.never_resend=0)
	AND NOT EXISTS (SELECT 1 FROM orders od WHERE od.provider_app_id=w.provider_app_id
		AND od.sandbox_id=w.sandbox_id AND od.sandbox_id != '' AND od.state IN (?, ?)
		AND w.window_start=(SELECT MAX(x.window_start) FROM usage_windows x
			WHERE x.provider_app_id=od.provider_app_id AND x.sandbox_id=od.sandbox_id))
	ORDER BY w.window_start LIMIT ?`

// The row whose item closed a sandbox stays for good, so a later report finds it. When it is as
// old as those that go, and nothing of it waits, its amounts go into its day and its items come
// out of it, once: the partial index leaves out the rows whose items are gone.
const closingWindowsQuery = `SELECT w.sandbox_id, w.window_start, w.account_items, w.charged, w.refused_items, w.taken_items
	FROM usage_windows AS w INDEXED BY usage_windows_closed_items
	WHERE w.provider_app_id=? AND w.window_start<? AND w.item_closed=1 AND length(w.account_items)>2
	AND NOT EXISTS (SELECT 1 FROM account_outbox p WHERE p.provider_app_id=w.provider_app_id
		AND p.sandbox_id=w.sandbox_id AND p.window_start=w.window_start AND p.sent_at=0 AND p.never_resend=0)
	ORDER BY w.window_start LIMIT ?`

// One index step per provider, however many minutes each of them has.
const windowProvidersQuery = `WITH RECURSIVE p(id) AS (
	SELECT MIN(provider_app_id) FROM usage_windows
	UNION ALL
	SELECT (SELECT MIN(w.provider_app_id) FROM usage_windows w WHERE w.provider_app_id>p.id) FROM p WHERE p.id IS NOT NULL)
	SELECT id FROM p WHERE id IS NOT NULL`

func (s *SQLiteStore) CleanOldRows(ctx context.Context, usageKeepDays int, now int64) (int64, error) {
	deadline := time.Now().Add(cleanPassBudget)
	cutoff := now - int64(usageKeepDays)*86400
	providers := []string{}
	prows, err := s.query(ctx, windowProvidersQuery)
	if err != nil {
		return 0, err
	}
	for prows.Next() {
		var p string
		if err := prows.Scan(&p); err != nil {
			prows.Close()
			return 0, err
		}
		providers = append(providers, p)
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return 0, err
	}
	var total int64
	for _, p := range providers {
		for {
			done, berr := s.step(ctx, deadline, func() (int64, error) {
				return s.cleanWindowBatch(ctx, p, cutoff)
			})
			total += done
			if berr != nil {
				return total, berr
			}
			if !moreBatches(done) {
				break
			}
		}
	}
	for {
		done, berr := s.step(ctx, deadline, func() (int64, error) {
			return s.cleanOutboxBatch(ctx, cutoff, now)
		})
		total += done
		if berr != nil {
			return total, berr
		}
		if !moreBatches(done) {
			break
		}
	}
	spendCutoff := time.Unix(now, 0).UTC().AddDate(0, 0, -spendKeepDays).Format("2006-01-02")
	s.queries.Add(1)
	if _, err := s.db.ExecContext(ctx, `DELETE FROM account_spend WHERE day < ?`, spendCutoff); err != nil {
		return total, err
	}
	if _, err := s.exec(ctx, `DELETE FROM order_stops WHERE ended_at < ?`, now-stopsKeptSecs); err != nil {
		return total, err
	}
	res, err := s.exec(ctx, `DELETE FROM grants WHERE valid_until < ?`, now-30*86400)
	if err != nil {
		return total, err
	}
	if n, nerr := res.RowsAffected(); nerr == nil {
		total += n
	}
	s.cleanForgottenPayers(ctx, deadline, now, &total)
	return total, nil
}

var payerForgetSecs = 3600

const cleanTripleVerdictsQuery = `DELETE FROM triple_verdicts WHERE rowid IN (
	SELECT t.rowid FROM triple_verdicts t INDEXED BY triple_verdicts_written
	WHERE t.written_at < ?1
	AND NOT EXISTS (SELECT 1 FROM orders o INDEXED BY orders_of_payer
		WHERE o.account_id = t.account_id AND o.principal_id = t.principal_id AND o.key_id = t.key_id
		AND o.state IN (?2, ?3))
	AND NOT EXISTS (SELECT 1 FROM waiting_sums w
		WHERE w.account_id = t.account_id AND w.principal_id = t.principal_id AND w.key_id = t.key_id)
	AND t.key_id NOT IN (SELECT value FROM json_each(?5))
	LIMIT ?4)`

const cleanKeyStatesQuery = `DELETE FROM key_states WHERE rowid IN (
	SELECT ks.rowid FROM key_states ks INDEXED BY key_states_written
	WHERE ks.written_at < ?1
	AND NOT EXISTS (SELECT 1 FROM orders o INDEXED BY orders_of_key
		WHERE o.key_id = ks.key_id AND o.state IN (?2, ?3))
	AND ks.key_id NOT IN (SELECT value FROM json_each(?5))
	LIMIT ?4)`

func (s *SQLiteStore) cleanForgottenPayers(ctx context.Context, deadline time.Time, now int64, total *int64) {
	for _, clean := range []struct {
		name  string
		query string
	}{
		{"triple_verdicts", cleanTripleVerdictsQuery},
		{"key_states", cleanKeyStatesQuery},
	} {
		for {
			done, err := s.step(ctx, deadline, func() (int64, error) {
				return s.cleanPayerRowsBatch(ctx, clean.query, now)
			})
			*total += done
			if err != nil {
				zap.L().Warn("the clean-up of remembered payers failed; it goes on in the next pass",
					zap.String("table", clean.name), zap.Error(err))
				break
			}
			if !moreBatches(done) {
				break
			}
		}
	}
}

func (s *SQLiteStore) cleanPayerRowsBatch(ctx context.Context, query string, now int64) (int64, error) {
	if err := s.cleanStatement(); err != nil {
		return 0, err
	}
	// The transaction has the only connection, so no start is written down between the list and the delete.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	s.queries.Add(1)
	res, err := tx.ExecContext(ctx, query, now-int64(payerForgetSecs), string(OrderPlacing), string(OrderOpen), cleanBatchRows, s.payersBeforeStarts())
	if err != nil {
		return 0, err
	}
	done, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return done, tx.Commit()
}

func (s *SQLiteStore) payersBeforeStarts() string {
	s.startsMu.Lock()
	defer s.startsMu.Unlock()
	list, _ := json.Marshal(slices.AppendSeq([]string{}, maps.Values(s.starts)))
	return string(list)
}

func (s *SQLiteStore) cleanStatement() error {
	if s.cleanHook != nil {
		return s.cleanHook()
	}
	return nil
}

func moreBatches(done int64) bool {
	return done >= int64(cleanBatchRows)
}

func (s *SQLiteStore) step(ctx context.Context, deadline time.Time, batch func() (int64, error)) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.cleanHook != nil {
		if err := s.cleanHook(); err != nil {
			return 0, err
		}
	}
	if time.Now().After(deadline) {
		return 0, nil
	}
	return batch()
}

func (s *SQLiteStore) cleanWindowBatch(ctx context.Context, provider string, cutoff int64) (int64, error) {
	if err := s.cleanStatement(); err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := s.cleanStatement(); err != nil {
		return 0, err
	}
	batch, err := s.scanOldWindows(ctx, tx, oldWindowsQuery, provider, cutoff, string(OrderOpen), string(OrderPlacing), cleanBatchRows)
	if err != nil {
		return 0, err
	}
	closing, err := s.scanOldWindows(ctx, tx, closingWindowsQuery, provider, cutoff, cleanBatchRows)
	if err != nil {
		return 0, err
	}
	dayTotals := map[[3]string]dayTotal{}
	for _, w := range append(append([]oldWindow{}, batch...), closing...) {
		if len(w.items) == 0 {
			continue
		}
		key, t := dayTotalOf(provider, w)
		cur := dayTotals[key]
		cur.minutes += t.minutes
		cur.accountMicros += t.accountMicros
		cur.providerMicros += t.providerMicros
		dayTotals[key] = cur
	}
	for key, t := range dayTotals {
		if err := s.cleanStatement(); err != nil {
			return 0, err
		}
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, `INSERT INTO usage_days (provider_app_id,account_id,day,minutes,account_micros,provider_micros)
			VALUES (?,?,?,?,?,?)
			ON CONFLICT(provider_app_id,account_id,day) DO UPDATE SET
			minutes=minutes+excluded.minutes,
			account_micros=account_micros+excluded.account_micros,
			provider_micros=provider_micros+excluded.provider_micros`,
			key[0], key[1], key[2], t.minutes, t.accountMicros, t.providerMicros); err != nil {
			return 0, err
		}
	}
	for _, w := range batch {
		if err := s.cleanStatement(); err != nil {
			return 0, err
		}
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, `DELETE FROM usage_windows WHERE provider_app_id=? AND sandbox_id=? AND window_start=?`,
			provider, w.sandboxID, w.window); err != nil {
			return 0, err
		}
	}
	for _, w := range closing {
		if err := s.cleanStatement(); err != nil {
			return 0, err
		}
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, `UPDATE usage_windows SET account_items='[]'
			WHERE provider_app_id=? AND sandbox_id=? AND window_start=?`,
			provider, w.sandboxID, w.window); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(batch)) + int64(len(closing)), nil
}

type oldWindow struct {
	sandboxID string
	window    int64
	items     []AccountItem
	charged   bool
	refused   map[string]bool
	taken     map[string]bool
}

func (s *SQLiteStore) scanOldWindows(ctx context.Context, tx *sql.Tx, query, provider string, args ...any) ([]oldWindow, error) {
	s.queries.Add(1)
	rows, err := tx.QueryContext(ctx, query, append([]any{provider, args[0]}, args[1:]...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []oldWindow
	for rows.Next() {
		var w oldWindow
		var itemsJSON, refusedJSON, takenJSON []byte
		var charged int64
		if err := rows.Scan(&w.sandboxID, &w.window, &itemsJSON, &charged, &refusedJSON, &takenJSON); err != nil {
			return nil, err
		}
		w.charged = charged != 0
		if len(itemsJSON) > 0 && string(itemsJSON) != "[]" && string(itemsJSON) != "null" {
			if err := json.Unmarshal(itemsJSON, &w.items); err != nil {
				return nil, err
			}
		}
		w.refused = map[string]bool{}
		if len(refusedJSON) > 0 && string(refusedJSON) != "[]" && string(refusedJSON) != "null" {
			var refusedIDs []string
			if err := json.Unmarshal(refusedJSON, &refusedIDs); err != nil {
				return nil, err
			}
			for _, id := range refusedIDs {
				w.refused[id] = true
			}
		}
		var taken []takenItem
		if len(takenJSON) > 0 && string(takenJSON) != "[]" && string(takenJSON) != "null" {
			if err := json.Unmarshal(takenJSON, &taken); err != nil {
				return nil, err
			}
			w.taken = map[string]bool{}
			for _, item := range taken {
				w.taken[item.E] = true
			}
		}
		batch = append(batch, w)
	}
	return batch, rows.Err()
}

func dayTotalOf(provider string, w oldWindow) ([3]string, dayTotal) {
	var t dayTotal
	if len(w.items) == 0 {
		return [3]string{}, t
	}
	key := [3]string{provider, w.items[0].AccountID, time.Unix(w.window, 0).UTC().Format("2006-01-02")}
	counted := false
	for _, it := range w.items {
		if w.refused[it.EventID] {
			continue
		}
		if len(w.taken) > 0 && !w.taken[it.EventID] {
			continue
		}
		if len(w.taken) == 0 && !w.charged {
			continue
		}
		t.accountMicros += it.AmountMicros
		t.providerMicros += it.ProviderMicros
		counted = true
	}
	if counted || w.charged && len(w.items) > 0 {
		t.minutes++
	}
	return key, t
}

type dayTotal struct {
	minutes, accountMicros, providerMicros int64
}

func (s *SQLiteStore) cleanOutboxBatch(ctx context.Context, cutoff, now int64) (int64, error) {
	if err := s.cleanStatement(); err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := s.cleanStatement(); err != nil {
		return 0, err
	}
	s.queries.Add(1)
	rows, err := tx.QueryContext(ctx, `SELECT seq FROM account_outbox WHERE
		(sent_at>0 AND sent_at<?)
		OR (never_resend=1 AND created_at<? AND NOT EXISTS (SELECT 1 FROM usage_windows w
			WHERE w.provider_app_id=account_outbox.provider_app_id
			AND w.sandbox_id=account_outbox.sandbox_id
			AND w.window_start=account_outbox.window_start)) LIMIT ?`,
		now-outboxSentKeepSecs, cutoff, cleanBatchRows)
	if err != nil {
		return 0, err
	}
	var seqs []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			rows.Close()
			return 0, err
		}
		seqs = append(seqs, seq)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(seqs) > 0 {
		if err := s.cleanStatement(); err != nil {
			return 0, err
		}
		ph := make([]string, len(seqs))
		args := make([]any, len(seqs))
		for i, v := range seqs {
			ph[i] = "?"
			args[i] = v
		}
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, `DELETE FROM account_outbox WHERE seq IN (`+strings.Join(ph, ",")+`)`, args...); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(seqs)), nil
}

func OpenSQLite(path string) (*SQLiteStore, error) {
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &SQLiteStore{db: db}, nil
}

func (s *SQLiteStore) Close() error { return s.db.Close() }

func (s *SQLiteStore) checkpointWAL(ctx context.Context) {
	s.queries.Add(1)
	s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
}

func (s *SQLiteStore) deletePlacingForwardTx(ctx context.Context, tx *sql.Tx, orderID string) (int64, error) {
	s.queries.Add(1)
	res, err := tx.ExecContext(ctx, `DELETE FROM placing_forwards WHERE order_id=?`, orderID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *SQLiteStore) SweepStrayPlacingForwards(ctx context.Context) error {
	res, err := s.exec(ctx, `DELETE FROM placing_forwards WHERE order_id NOT IN (SELECT id FROM orders WHERE state=?)`, string(OrderPlacing))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.checkpointWAL(ctx)
	}
	return nil
}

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
	`CREATE TABLE IF NOT EXISTS last_keys (
		address TEXT PRIMARY KEY,
		account_id TEXT NOT NULL,
		principal_id TEXT NOT NULL,
		key_id TEXT NOT NULL,
		role TEXT NOT NULL DEFAULT '',
		usable INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		asked_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS app_identities (
		app_id TEXT PRIMARY KEY,
		signer TEXT NOT NULL,
		tls_pins TEXT NOT NULL,
		verified_at INTEGER NOT NULL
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
		closed_at INTEGER NOT NULL DEFAULT 0,
		stop_count INTEGER NOT NULL DEFAULT 0,
		started_at INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS orders_provider_sandbox ON orders(provider_app_id, sandbox_id) WHERE sandbox_id != ''`,
	`CREATE INDEX IF NOT EXISTS orders_sandbox_reuse ON orders(sandbox_id) WHERE sandbox_id != ''`,
	`CREATE INDEX IF NOT EXISTS orders_account ON orders(account_id, state)`,
	`CREATE TABLE IF NOT EXISTS usage_windows (
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL,
		window_start INTEGER NOT NULL,
		item_json BLOB NOT NULL,
		amounts_json BLOB,
		answer_json BLOB NOT NULL,
		account_items BLOB NOT NULL DEFAULT '[]',
		sent_at INTEGER NOT NULL DEFAULT 0,
		attempts INTEGER NOT NULL DEFAULT 0,
		received_at INTEGER NOT NULL,
		answered_stop INTEGER NOT NULL DEFAULT 0,
		run_secs INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (provider_app_id, sandbox_id, window_start)
	)`,
	`ALTER TABLE usage_windows ADD COLUMN answered_stop INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE usage_windows ADD COLUMN run_secs INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE usage_windows ADD COLUMN stop_capped INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE usage_windows ADD COLUMN item_closed INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE orders ADD COLUMN started_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN refresh_note TEXT NOT NULL DEFAULT ''`,
	`CREATE TABLE IF NOT EXISTS feed_state (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		cursor TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS account_outbox (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL,
		window_start INTEGER NOT NULL,
		account_id TEXT NOT NULL DEFAULT '',
		items_json BLOB NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		sent_at INTEGER NOT NULL DEFAULT 0,
		never_resend INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		UNIQUE (provider_app_id, sandbox_id, window_start)
	)`,
	`CREATE TABLE IF NOT EXISTS user_nonces (
		nonce TEXT PRIMARY KEY,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS app_nonces (
		nonce TEXT PRIMARY KEY,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS placing_forwards (
		order_id TEXT PRIMARY KEY,
		provider_app_id TEXT NOT NULL,
		forward_body BLOB NOT NULL,
		payload BLOB NOT NULL,
		updated_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS triple_verdicts (
		account_id TEXT NOT NULL,
		principal_id TEXT NOT NULL,
		key_id TEXT NOT NULL,
		serve INTEGER NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		refreshed_at INTEGER NOT NULL,
		PRIMARY KEY (account_id, principal_id, key_id)
	)`,
	`CREATE TABLE IF NOT EXISTS key_states (
		key_id TEXT PRIMARY KEY,
		usable INTEGER NOT NULL,
		refreshed_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS order_work_claims (
		order_id TEXT PRIMARY KEY,
		held_until INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS provider_snapshots (
		provider_app_id TEXT NOT NULL,
		name TEXT NOT NULL,
		cpu INTEGER NOT NULL,
		mem_gb INTEGER NOT NULL,
		disk_gb INTEGER NOT NULL,
		PRIMARY KEY (provider_app_id, name)
	)`,
	`CREATE TABLE IF NOT EXISTS provider_deletes (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		order_id TEXT NOT NULL,
		provider_app_id TEXT NOT NULL,
		sandbox_id TEXT NOT NULL DEFAULT '',
		payload BLOB NOT NULL,
		attempts INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		next_try_at INTEGER NOT NULL,
		done INTEGER NOT NULL DEFAULT 0,
		alerted INTEGER NOT NULL DEFAULT 0,
		UNIQUE (order_id, provider_app_id, sandbox_id)
	)`,
	// These tables keep every minute, order and delete: without an index each
	// report and each pass would read the whole history.
	`CREATE INDEX IF NOT EXISTS usage_windows_minute ON usage_windows(provider_app_id, window_start)`,
	`CREATE INDEX IF NOT EXISTS usage_windows_cleanable ON usage_windows(provider_app_id, window_start) WHERE item_closed=0`,
	`CREATE INDEX IF NOT EXISTS usage_windows_item_closed ON usage_windows(provider_app_id, sandbox_id) WHERE item_closed=1`,
	`DROP INDEX IF EXISTS account_outbox_pending`,
	`CREATE INDEX IF NOT EXISTS orders_state ON orders(state, provider_app_id)`,
	`CREATE INDEX IF NOT EXISTS provider_deletes_due ON provider_deletes(next_try_at) WHERE done=0 AND alerted=0`,
	`CREATE TABLE IF NOT EXISTS usage_days (
		provider_app_id TEXT NOT NULL,
		account_id TEXT NOT NULL,
		day TEXT NOT NULL,
		minutes INTEGER NOT NULL DEFAULT 0,
		account_micros INTEGER NOT NULL DEFAULT 0,
		provider_micros INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (provider_app_id, account_id, day)
	)`,
	`CREATE INDEX IF NOT EXISTS account_outbox_sent_age ON account_outbox(sent_at) WHERE sent_at>0`,
	`CREATE INDEX IF NOT EXISTS account_outbox_refused_age ON account_outbox(created_at) WHERE never_resend=1`,
	`CREATE TABLE IF NOT EXISTS provider_decisions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		app_id TEXT NOT NULL,
		at INTEGER NOT NULL,
		by TEXT NOT NULL,
		action TEXT NOT NULL,
		reason TEXT NOT NULL,
		owner TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS provider_decisions_app ON provider_decisions(app_id, id)`,
	`CREATE TABLE IF NOT EXISTS grants (
		owner TEXT NOT NULL,
		grantee TEXT NOT NULL,
		app_id TEXT NOT NULL DEFAULT '',
		actions TEXT NOT NULL DEFAULT '',
		valid_until INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (owner, grantee)
	) WITHOUT ROWID`,
	`ALTER TABLE orders ADD COLUMN ordered_by TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE orders ADD COLUMN ordered_by_app TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE orders ADD COLUMN for_key TEXT NOT NULL DEFAULT ''`,
	`CREATE INDEX IF NOT EXISTS orders_by_orderer ON orders(ordered_by, sandbox_id) WHERE ordered_by != ''`,
	`CREATE INDEX IF NOT EXISTS orders_for_key ON orders(ordered_by, for_key, state) WHERE ordered_by != ''`,
	`CREATE INDEX IF NOT EXISTS grants_grantee ON grants(grantee)`,
	`ALTER TABLE orders ADD COLUMN stop_asked_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE orders ADD COLUMN stop_reason TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE orders ADD COLUMN stop_confirmed_at INTEGER NOT NULL DEFAULT 0`,
	`CREATE TABLE IF NOT EXISTS order_stops (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		order_id TEXT NOT NULL,
		counts_from INTEGER NOT NULL,
		ended_at INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS order_stops_of_order ON order_stops(order_id, ended_at)`,
	`ALTER TABLE orders ADD COLUMN stop_presses INTEGER NOT NULL DEFAULT 0`,
	`CREATE INDEX IF NOT EXISTS orders_open_payers ON orders(state, opened_at)`,
	`ALTER TABLE triple_verdicts ADD COLUMN payer_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE triple_verdicts ADD COLUMN cursor INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE key_states ADD COLUMN cursor INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE triple_verdicts ADD COLUMN scopes TEXT NOT NULL DEFAULT '[]'`,
	`ALTER TABLE triple_verdicts ADD COLUMN written_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE key_states ADD COLUMN expires_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE key_states ADD COLUMN written_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE key_states ADD COLUMN marked_at INTEGER NOT NULL DEFAULT 0`,
	accountKindTable,
	`ALTER TABLE account_outbox ADD COLUMN next_try_at INTEGER NOT NULL DEFAULT 0`,
	`DROP INDEX IF EXISTS usage_windows_resendable`,
	`DROP INDEX IF EXISTS account_outbox_waiting`,
	`DROP INDEX IF EXISTS account_outbox_wait_sums`,
	`CREATE INDEX IF NOT EXISTS account_outbox_due ON account_outbox(account_id, window_start, seq, next_try_at) WHERE sent_at=0 AND never_resend=0`,
	`CREATE INDEX IF NOT EXISTS triple_verdicts_written ON triple_verdicts(written_at)`,
	`CREATE INDEX IF NOT EXISTS key_states_written ON key_states(written_at)`,
	`CREATE INDEX IF NOT EXISTS orders_of_payer ON orders(account_id, principal_id, key_id, state)`,
	`CREATE INDEX IF NOT EXISTS orders_of_key ON orders(key_id, state)`,
	`ALTER TABLE account_outbox ADD COLUMN item_held INTEGER NOT NULL DEFAULT 0`,
	`CREATE INDEX IF NOT EXISTS account_outbox_held_due ON account_outbox(account_id, window_start, seq) WHERE sent_at=0 AND never_resend=0 AND item_held=1`,
	`CREATE INDEX IF NOT EXISTS usage_windows_closed_items ON usage_windows(provider_app_id, window_start) WHERE item_closed=1 AND length(account_items)>2`,
	`ALTER TABLE grants ADD COLUMN key_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE feed_state ADD COLUMN wallets_answered INTEGER NOT NULL DEFAULT 0`,
}

var entryListingColumns = []string{
	`ALTER TABLE listings ADD COLUMN admission TEXT NOT NULL DEFAULT 'pending'`,
	`ALTER TABLE listings ADD COLUMN admission_by TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN admission_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN admission_reason TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN admission_owner TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN suspended INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN code TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN code_note TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN code_approved INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN running_code TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN code_read_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN region TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE listings ADD COLUMN last_checkin_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN last_report_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN checked_at INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE listings ADD COLUMN version INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE provider_snapshots ADD COLUMN image_hash TEXT NOT NULL DEFAULT ''`,
	`CREATE INDEX IF NOT EXISTS listings_never_admitted ON listings(admission, last_checkin_at)`,
}

// addEntryColumns turns the listings of the version before, which their owners
// had signed, into providers that wait for an admin. It happens once, with the
// columns: a start that is cut off must not leave them admitted.
func (s *SQLiteStore) addEntryColumns() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for i, m := range entryListingColumns {
		if _, err := tx.Exec(m); err != nil {
			if i == 0 && strings.Contains(err.Error(), "duplicate column name") {
				return nil
			}
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE listings SET state='pending'`); err != nil {
		return err
	}
	return tx.Commit()
}

// addChargedColumn marks what a database from before the column has charged,
// once: the update reads every minute there is.
func (s *SQLiteStore) addChargedColumn() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`ALTER TABLE usage_windows ADD COLUMN charged INTEGER NOT NULL DEFAULT 0`); err != nil {
		if strings.Contains(err.Error(), "duplicate column name") {
			return nil
		}
		return err
	}
	if _, err := tx.Exec(`UPDATE usage_windows SET charged=1 WHERE EXISTS
		(SELECT 1 FROM account_outbox o WHERE o.provider_app_id=usage_windows.provider_app_id
			AND o.sandbox_id=usage_windows.sandbox_id AND o.window_start=usage_windows.window_start AND o.sent_at>0)`); err != nil {
		return err
	}
	return tx.Commit()
}

// addKeyAddressColumn takes the wallet of an order from its key id, which was
// the wallet's address in the versions before the column.
func (s *SQLiteStore) addKeyAddressColumn() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`ALTER TABLE orders ADD COLUMN key_address TEXT NOT NULL DEFAULT ''`); err != nil {
		if strings.Contains(err.Error(), "duplicate column name") {
			return nil
		}
		return err
	}
	if _, err := tx.Exec(`UPDATE orders SET key_address=lower(key_id) WHERE length(key_id)=42 AND key_id LIKE '0x%'`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) addRefusedItemsColumn() error {
	if _, err := s.db.Exec(`ALTER TABLE usage_windows ADD COLUMN refused_items BLOB NOT NULL DEFAULT '[]'`); err != nil {
		if strings.Contains(err.Error(), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) addResendColumn() error {
	if _, err := s.db.Exec(`ALTER TABLE account_outbox ADD COLUMN resend INTEGER NOT NULL DEFAULT 0`); err != nil {
		if strings.Contains(err.Error(), "duplicate column name") {
			return nil
		}
		return err
	}
	return nil
}

func (s *SQLiteStore) addWaitingChargeColumns() error {
	present := map[string]bool{}
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info('account_outbox')`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		present[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if !present["principal_id"] {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, m := range []string{
			`ALTER TABLE account_outbox ADD COLUMN principal_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE account_outbox ADD COLUMN key_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE account_outbox ADD COLUMN micros INTEGER NOT NULL DEFAULT 0`,
		} {
			if _, err := tx.Exec(m); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE account_outbox SET
			principal_id=COALESCE(json_extract(items_json,'$[0].principal_id'),''),
			key_id=COALESCE(json_extract(items_json,'$[0].key_id'),''),
			micros=COALESCE((SELECT SUM(json_extract(j.value,'$.amount_micros')) FROM json_each(account_outbox.items_json) AS j),0)`); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// What waits is added up by the database as the rows come and go, whoever
// writes them. A day of an outage leaves a row per sandbox and minute, and
// every report, create and start asks for the sums.
var waitingSumsMade = []string{
	`CREATE TABLE waiting_sums (
		account_id TEXT NOT NULL,
		principal_id TEXT NOT NULL,
		key_id TEXT NOT NULL,
		micros INTEGER NOT NULL,
		minutes INTEGER NOT NULL,
		PRIMARY KEY (account_id, principal_id, key_id)
	) WITHOUT ROWID`,
	`INSERT INTO waiting_sums SELECT account_id, principal_id, key_id, SUM(micros), COUNT(*) FROM account_outbox
		WHERE sent_at=0 AND never_resend=0 AND resend=0 GROUP BY account_id, principal_id, key_id`,
	`CREATE TRIGGER account_outbox_waits_more AFTER INSERT ON account_outbox
	WHEN NEW.sent_at=0 AND NEW.never_resend=0 AND NEW.resend=0
	BEGIN
		INSERT INTO waiting_sums VALUES (NEW.account_id, NEW.principal_id, NEW.key_id, NEW.micros, 1)
		ON CONFLICT(account_id, principal_id, key_id) DO UPDATE SET micros=micros+excluded.micros, minutes=minutes+1;
	END`,
	`CREATE TRIGGER account_outbox_waits_less AFTER DELETE ON account_outbox
	WHEN OLD.sent_at=0 AND OLD.never_resend=0 AND OLD.resend=0
	BEGIN
		UPDATE waiting_sums SET micros=micros-OLD.micros, minutes=minutes-1
			WHERE account_id=OLD.account_id AND principal_id=OLD.principal_id AND key_id=OLD.key_id;
		DELETE FROM waiting_sums
			WHERE account_id=OLD.account_id AND principal_id=OLD.principal_id AND key_id=OLD.key_id AND minutes=0;
	END`,
	`CREATE TRIGGER account_outbox_waits_change AFTER UPDATE OF sent_at, never_resend, resend, micros, account_id, principal_id, key_id ON account_outbox
	BEGIN
		UPDATE waiting_sums SET micros=micros-OLD.micros, minutes=minutes-1
			WHERE OLD.sent_at=0 AND OLD.never_resend=0 AND OLD.resend=0
			AND account_id=OLD.account_id AND principal_id=OLD.principal_id AND key_id=OLD.key_id;
		INSERT INTO waiting_sums SELECT NEW.account_id, NEW.principal_id, NEW.key_id, NEW.micros, 1
			WHERE NEW.sent_at=0 AND NEW.never_resend=0 AND NEW.resend=0
			ON CONFLICT(account_id, principal_id, key_id) DO UPDATE SET micros=micros+excluded.micros, minutes=minutes+1;
		DELETE FROM waiting_sums
			WHERE account_id=OLD.account_id AND principal_id=OLD.principal_id AND key_id=OLD.key_id AND minutes=0;
	END`,
}

// Which charge has waited longest, without those that the account service
// holds back. The release before reads account_outbox_waiting_since, which has
// them in it. Its database keeps that index, so that it can be started on it
// again; the next release drops it.
func (s *SQLiteStore) addWaitingFirstIndex() error {
	_, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS account_outbox_waiting_first ON account_outbox(created_at) WHERE sent_at=0 AND never_resend=0 AND resend=0 AND account_id!='' AND item_held=0`)
	return err
}

func (s *SQLiteStore) addWaitingSums() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var there bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='waiting_sums')`).Scan(&there); err != nil || there {
		return err
	}
	for _, m := range waitingSumsMade {
		if _, err := tx.Exec(m); err != nil {
			return err
		}
	}
	return tx.Commit()
}

const waitingChargesGrouped = `SELECT w.account_id, w.principal_id, w.key_id, COALESCE(NULLIF(t.payer_id,''), w.account_id), w.micros
	FROM waiting_sums w LEFT JOIN triple_verdicts t
	ON t.account_id=w.account_id AND t.principal_id=w.principal_id AND t.key_id=w.key_id`

const usageWindowsTakenIndex = `CREATE INDEX IF NOT EXISTS usage_windows_taken_since ON usage_windows(taken_at)`

func (s *SQLiteStore) addTakenColumns() error {
	present := map[string]bool{}
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info('usage_windows')`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		present[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if present["taken_items"] {
		_, err := s.db.Exec(usageWindowsTakenIndex)
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, m := range []string{
		`ALTER TABLE usage_windows ADD COLUMN taken_items BLOB NOT NULL DEFAULT '[]'`,
		`ALTER TABLE usage_windows ADD COLUMN taken_at INTEGER NOT NULL DEFAULT 0`,
		usageWindowsTakenIndex,
	} {
		if _, err := tx.Exec(m); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE usage_windows SET taken_at=window_start+60 WHERE charged=1`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) WaitingChargesByTriple(ctx context.Context) ([]WaitingCharge, error) {
	rows, err := s.query(ctx, waitingChargesGrouped)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WaitingCharge
	for rows.Next() {
		var w WaitingCharge
		if err := rows.Scan(&w.AccountID, &w.PrincipalID, &w.KeyID, &w.PayerID, &w.Micros); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

const accountSpendTable = `CREATE TABLE account_spend (
	account_id TEXT NOT NULL,
	day TEXT NOT NULL,
	micros INTEGER NOT NULL,
	PRIMARY KEY (account_id, day)
) WITHOUT ROWID`

const spendKeepDays = 62

// addAccountSpend starts the spend of an account, one row per day, from what
// usage_days and the windows that are left add up to, once: only the current
// and the last month are looked at, so a start on a long-lived database reads
// a bounded slice of it.
func (s *SQLiteStore) addAccountSpend() error {
	var name string
	err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='account_spend'`).Scan(&name)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(accountSpendTable); err != nil {
		return err
	}
	now := time.Now().UTC()
	thisMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	lastMonth := thisMonth.AddDate(0, -1, 0)
	if _, err := tx.Exec(`INSERT INTO account_spend (account_id,day,micros)
		SELECT account_id, day, SUM(account_micros) FROM usage_days WHERE day >= ?
		GROUP BY account_id, day
		ON CONFLICT(account_id,day) DO UPDATE SET micros=micros+excluded.micros`,
		lastMonth.Format("2006-01-02")); err != nil {
		return err
	}
	rows, err := tx.Query(`SELECT window_start, account_items, refused_items FROM usage_windows w WHERE window_start >= ?
		AND NOT (refused_items='[]' AND EXISTS (SELECT 1 FROM account_outbox o WHERE o.provider_app_id=w.provider_app_id
			AND o.sandbox_id=w.sandbox_id AND o.window_start=w.window_start AND o.never_resend=1))`,
		lastMonth.Unix())
	if err != nil {
		return err
	}
	spend := map[[2]string]int64{}
	for rows.Next() {
		var windowStart int64
		var itemsJSON, refusedJSON []byte
		if err := rows.Scan(&windowStart, &itemsJSON, &refusedJSON); err != nil {
			rows.Close()
			return err
		}
		refused := map[string]bool{}
		if len(refusedJSON) > 0 && string(refusedJSON) != "[]" && string(refusedJSON) != "null" {
			var refusedIDs []string
			if err := json.Unmarshal(refusedJSON, &refusedIDs); err != nil {
				rows.Close()
				return err
			}
			for _, id := range refusedIDs {
				refused[id] = true
			}
		}
		var items []AccountItem
		if len(itemsJSON) > 0 && string(itemsJSON) != "[]" && string(itemsJSON) != "null" {
			if err := json.Unmarshal(itemsJSON, &items); err != nil {
				rows.Close()
				return err
			}
		}
		day := time.Unix(windowStart, 0).UTC().Format("2006-01-02")
		for _, it := range items {
			if refused[it.EventID] {
				continue
			}
			spend[[2]string{it.AccountID, day}] += it.AmountMicros
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if err := s.upsertSpendTx(tx, spend); err != nil {
		return err
	}
	return tx.Commit()
}

// SQLite takes at most 32,766 values in one statement; a row here has three.
const spendRowsAtOnce = 2000

func (s *SQLiteStore) upsertSpendTx(tx *sql.Tx, spend map[[2]string]int64) error {
	if len(spend) == 0 {
		return nil
	}
	keys := make([][2]string, 0, len(spend))
	for k := range spend {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	for part := range slices.Chunk(keys, spendRowsAtOnce) {
		values := make([]string, 0, len(part))
		args := make([]any, 0, len(part)*3)
		for _, k := range part {
			values = append(values, "(?,?,?)")
			args = append(args, k[0], k[1], spend[k])
		}
		s.queries.Add(1)
		if _, err := tx.Exec(`INSERT INTO account_spend (account_id,day,micros) VALUES `+strings.Join(values, ",")+
			` ON CONFLICT(account_id,day) DO UPDATE SET micros=micros+excluded.micros`, args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) Migrate() error {
	for _, m := range migrations {
		if _, err := s.db.Exec(m); err != nil {
			if strings.Contains(err.Error(), "duplicate column name") {
				continue
			}
			return fmt.Errorf("migrate: %w", err)
		}
	}
	if err := s.addChargedColumn(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.addKeyAddressColumn(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS orders_of_wallet ON orders(key_address, state) WHERE key_address != ''`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.addRefusedItemsColumn(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.addResendColumn(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.addWaitingChargeColumns(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.addTakenColumns(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.addWaitingSums(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.addWaitingFirstIndex(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.addEntryColumns(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.addAccountSpend(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	if err := s.dropSignedListings(); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	s.QueryCountReset()
	return nil
}

func (s *SQLiteStore) dropSignedListings() error {
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info('listings')`)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		present[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, column := range []string{`registry`, `chain_id`, `nonce`, `expires_at`} {
		if !present[column] {
			continue
		}
		if _, err := tx.Exec(`ALTER TABLE listings DROP COLUMN ` + column); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`DROP TABLE IF EXISTS listing_nonces`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) UpsertListing(ctx context.Context, l *Listing) error {
	if l.Admission == "" {
		l.Admission = AdmissionPending
	}
	running, err := json.Marshal(l.RunningCode)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, `INSERT INTO listings
		(app_id,url,payout,owner,state,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,sealed_only,broker_app_id,first_listed_at,created_at,updated_at,
		admission,admission_by,admission_at,admission_reason,admission_owner,suspended,code,code_note,code_approved,running_code,code_read_at,region,last_checkin_at,last_report_at,checked_at,version)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(app_id) DO UPDATE SET
		url=excluded.url, payout=excluded.payout, owner=excluded.owner,
		state=excluded.state,
		cpu_ksec_micros=excluded.cpu_ksec_micros,
		mem_gb_ksec_micros=excluded.mem_gb_ksec_micros,
		disk_gb_kmin_micros=excluded.disk_gb_kmin_micros,
		sealed_only=excluded.sealed_only, broker_app_id=excluded.broker_app_id,
		first_listed_at=excluded.first_listed_at,
		updated_at=excluded.updated_at, version=version+1`,
		l.AppID, l.URL, l.Payout, l.Owner, string(l.State),
		l.Rate.CPUKSecMicros, l.Rate.MemGBKSecMicros, l.Rate.DiskGBKMinMicros,
		boolInt(l.SealedOnly), l.BrokerAppID, l.FirstListedAt, l.CreatedAt, l.UpdatedAt,
		string(l.Admission), l.AdmissionBy, l.AdmissionAt, l.AdmissionReason, l.AdmissionOwner,
		boolInt(l.Suspended), l.Code, l.CodeNote, boolInt(l.CodeApproved), string(running),
		l.CodeReadAt, l.Region, l.LastCheckinAt, l.LastReportAt, l.CheckedAt, l.Version)
	return err
}

func snapshotNote(duplicates, truncated int) string {
	var parts []string
	if duplicates > 0 {
		parts = append(parts, fmt.Sprintf("duplicates=%d", duplicates))
	}
	if truncated > 0 {
		parts = append(parts, fmt.Sprintf("truncated=%d", truncated))
	}
	return strings.Join(parts, "; ")
}

func prepareSnapshots(snaps []SnapshotSize) ([]SnapshotSize, int, int) {
	kept := make([]SnapshotSize, 0, len(snaps))
	seen := map[string]bool{}
	duplicates := 0
	for _, sn := range snaps {
		if seen[sn.Name] {
			duplicates++
			continue
		}
		seen[sn.Name] = true
		kept = append(kept, sn)
	}
	sort.Slice(kept, func(i, j int) bool { return kept[i].Name < kept[j].Name })
	truncated := 0
	if len(kept) > 500 {
		truncated = len(kept) - 500
		kept = kept[:500]
	}
	return kept, duplicates, truncated
}

func replaceSnapshotsTx(ctx context.Context, tx *sql.Tx, appID string, snaps []SnapshotSize) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM provider_snapshots WHERE provider_app_id=?`, appID); err != nil {
		return err
	}
	for _, sn := range snaps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO provider_snapshots (provider_app_id,name,cpu,mem_gb,disk_gb,image_hash) VALUES (?,?,?,?,?,?)`,
			appID, sn.Name, sn.CPU, sn.MemGB, sn.DiskGB, sn.ImageHash); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) WriteCheck(ctx context.Context, appID string, fromVersion int64, w CheckWrite) (bool, error) {
	kept, _, _ := prepareSnapshots(w.Snaps)
	running, err := json.Marshal(w.RunningCode)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE listings SET
		url=?, owner=?, payout=?, region=?, cpu_ksec_micros=?, mem_gb_ksec_micros=?, disk_gb_kmin_micros=?,
		sealed_only=?, broker_app_id=?, code=?, code_note=?, code_approved=?, running_code=?, code_read_at=?,
		refresh_note=?, state=?, suspended=?, checked_at=?, updated_at=?,
		first_listed_at=CASE WHEN ?='listed' AND first_listed_at=0 THEN ? ELSE first_listed_at END,
		version=version+1,
		admission=CASE WHEN ?='' THEN admission ELSE ? END
		WHERE app_id=? AND version=?`,
		w.URL, w.Owner, w.Payout, w.Region, w.Rate.CPUKSecMicros, w.Rate.MemGBKSecMicros, w.Rate.DiskGBKMinMicros,
		boolInt(w.SealedOnly), w.BrokerAppID, w.Code, w.CodeNote, boolInt(w.CodeApproved), string(running), w.CodeReadAt,
		w.Note, string(w.State), boolInt(w.Suspended), w.CheckedAt, w.CheckedAt,
		string(w.State), w.CheckedAt, string(w.Admission), string(w.Admission), appID, fromVersion)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		return false, nil
	}
	if w.SnapsRead {
		if err := replaceSnapshotsTx(ctx, tx, appID, kept); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *SQLiteStore) insertDecisionTx(ctx context.Context, tx *sql.Tx, d Decision, keep int) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO provider_decisions (app_id,at,by,action,reason,owner) VALUES (?,?,?,?,?,?)`,
		d.AppID, d.At, d.By, d.Action, d.Reason, d.Owner); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM provider_decisions WHERE app_id=? AND id NOT IN
		(SELECT id FROM provider_decisions WHERE app_id=? ORDER BY id DESC LIMIT ?)`, d.AppID, d.AppID, keep)
	return err
}

// AdmitListing is false when the provider is admitted for this owner already, or
// when an admin has decided about it since it was seen: the looks before an
// admission take a while, and a stop given meanwhile holds.
func (s *SQLiteStore) AdmitListing(ctx context.Context, seen *Listing, by, owner string, at int64) (bool, error) {
	return s.admit(ctx, seen.AppID, by, owner, at,
		`(admission!='admitted' OR admission_owner!=?) AND admission_at=? AND (admission!='stopped' OR ?)`,
		owner, seen.AdmissionAt, boolInt(seen.Admission == AdmissionStopped))
}

// AdmitWaiting is an admission that nobody has decided, so it does not overrule
// an admin who has stopped the provider in the meantime.
func (s *SQLiteStore) AdmitWaiting(ctx context.Context, appID, owner string, at int64) (bool, error) {
	return s.admit(ctx, appID, "auto", owner, at, `admission='pending'`)
}

// admit leaves a provider whose last check failed suspended until a good one:
// it may never have said what it charges.
func (s *SQLiteStore) admit(ctx context.Context, appID, by, owner string, at int64, when string, whenArgs ...any) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE listings SET
		admission='admitted', admission_by=?, admission_at=?, admission_reason='', admission_owner=?, owner=?,
		suspended=suspended OR refresh_note!='',
		state=CASE WHEN suspended OR refresh_note!='' THEN 'suspended' ELSE 'listed' END,
		first_listed_at=CASE WHEN suspended OR refresh_note!='' OR first_listed_at>0 THEN first_listed_at ELSE ? END,
		updated_at=?, version=version+1
		WHERE app_id=? AND `+when, append([]any{by, at, owner, owner, at, at, appID}, whenArgs...)...)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		return false, nil
	}
	if err := s.insertDecisionTx(ctx, tx, Decision{AppID: appID, At: at, By: by, Action: "admit", Owner: owner}, 20); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *SQLiteStore) StopListing(ctx context.Context, appID, by, reason string, at int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE listings SET
		admission='stopped', admission_by=?, admission_at=?, admission_reason=?,
		state='stopped', updated_at=?, version=version+1
		WHERE app_id=? AND admission!='stopped'`, by, at, reason, at, appID)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		return false, nil
	}
	if err := s.insertDecisionTx(ctx, tx, Decision{AppID: appID, At: at, By: by, Action: "stop", Reason: reason}, 20); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// AddStranger stores a provider that checks in for the first time; a row that is
// there already stays as it is. Of more than max that were never admitted, those
// that have been silent for longest go, unless a sandbox runs there.
func (s *SQLiteStore) AddStranger(ctx context.Context, l *Listing, max int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO listings
		(app_id,url,payout,owner,state,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,sealed_only,broker_app_id,created_at,updated_at,admission)
		VALUES (?,?,'',?,?,0,0,0,0,?,?,?,?) ON CONFLICT(app_id) DO NOTHING`,
		l.AppID, l.URL, l.Owner, string(l.State), l.BrokerAppID, l.CreatedAt, l.UpdatedAt, string(l.Admission)); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM listings WHERE app_id IN (
		SELECT l.app_id FROM listings l WHERE `+neverAdmittedCond+` AND l.app_id != ?
		AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.provider_app_id=l.app_id AND o.state IN ('placing','open'))
		ORDER BY l.last_checkin_at, l.created_at, l.app_id
		LIMIT MAX(0, (SELECT COUNT(*) FROM listings l WHERE `+neverAdmittedCond+`) - ?))`, l.AppID, max)
	if err != nil {
		return err
	}
	if gone, err := res.RowsAffected(); err != nil {
		return err
	} else if gone > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM provider_snapshots WHERE provider_app_id NOT IN (SELECT app_id FROM listings)`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) TouchCheckin(ctx context.Context, appID string, at int64) error {
	_, err := s.exec(ctx, `UPDATE listings SET last_checkin_at=? WHERE app_id=?`, at, appID)
	return err
}

func (s *SQLiteStore) TouchReport(ctx context.Context, appID string, at int64) error {
	_, err := s.exec(ctx, `UPDATE listings SET last_report_at=? WHERE app_id=?`, at, appID)
	return err
}

func (s *SQLiteStore) InsertProviderDecision(ctx context.Context, d Decision) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.insertDecisionTx(ctx, tx, d, 20); err != nil {
		return err
	}
	return tx.Commit()
}

const neverAdmittedCond = `l.admission='pending' AND l.admission_owner=''`

func (s *SQLiteStore) NeverAdmittedAppIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := s.query(ctx, `SELECT l.app_id FROM listings l WHERE `+neverAdmittedCond)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var appID string
		if err := rows.Scan(&appID); err != nil {
			return nil, err
		}
		out[appID] = true
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DropSilentStrangers(ctx context.Context, silentBefore int64) (int64, error) {
	victims := []string{}
	rows, err := s.query(ctx, `SELECT l.app_id FROM listings l WHERE `+neverAdmittedCond+`
		AND l.last_checkin_at > 0 AND l.last_checkin_at < ?
		AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.provider_app_id=l.app_id AND o.state IN ('placing','open'))`,
		silentBefore)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var appID string
		if err := rows.Scan(&appID); err != nil {
			rows.Close()
			return 0, err
		}
		victims = append(victims, appID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(victims) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, appID := range victims {
		if _, err := tx.ExecContext(ctx, `DELETE FROM provider_snapshots WHERE provider_app_id=?`, appID); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM listings WHERE app_id=? AND admission='pending'`, appID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(victims)), nil
}

func (s *SQLiteStore) AllProviderDecisions(ctx context.Context, limit int) (map[string][]Decision, error) {
	rows, err := s.query(ctx, `SELECT id,app_id,at,by,action,reason,owner FROM provider_decisions
		WHERE id IN (SELECT id FROM (SELECT id, app_id, ROW_NUMBER() OVER (PARTITION BY app_id ORDER BY id DESC) rn
			FROM provider_decisions) WHERE rn <= ?) ORDER BY app_id, id DESC`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]Decision{}
	for rows.Next() {
		var d Decision
		if err := rows.Scan(&d.ID, &d.AppID, &d.At, &d.By, &d.Action, &d.Reason, &d.Owner); err != nil {
			return nil, err
		}
		out[d.AppID] = append(out[d.AppID], d)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) OpenOrderCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := s.query(ctx, `SELECT provider_app_id, COUNT(*) FROM orders
		WHERE state IN ('placing','open') GROUP BY provider_app_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var appID string
		var n int64
		if err := rows.Scan(&appID, &n); err != nil {
			return nil, err
		}
		out[appID] = n
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ProviderDecisions(ctx context.Context, appID string, limit int) ([]Decision, error) {
	rows, err := s.query(ctx, `SELECT id,app_id,at,by,action,reason,owner FROM provider_decisions WHERE app_id=? ORDER BY id DESC LIMIT ?`, appID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Decision
	for rows.Next() {
		var d Decision
		if err := rows.Scan(&d.ID, &d.AppID, &d.At, &d.By, &d.Action, &d.Reason, &d.Owner); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func (s *SQLiteStore) scanListing(row interface{ Scan(...any) error }) (*Listing, error) {
	l := &Listing{}
	var sealed, suspended, codeApproved int64
	var running string
	var admission string
	err := row.Scan(&l.AppID, &l.URL, &l.Payout, &l.Owner, &l.State,
		&l.Rate.CPUKSecMicros, &l.Rate.MemGBKSecMicros, &l.Rate.DiskGBKMinMicros,
		&sealed, &l.BrokerAppID, &l.FirstListedAt, &l.CreatedAt, &l.UpdatedAt, &l.RefreshNote,
		&admission, &l.AdmissionBy, &l.AdmissionAt, &l.AdmissionReason, &l.AdmissionOwner,
		&suspended, &l.Code, &l.CodeNote, &codeApproved, &running, &l.CodeReadAt, &l.Region,
		&l.LastCheckinAt, &l.LastReportAt, &l.CheckedAt, &l.Version)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	l.SealedOnly = sealed != 0
	l.Suspended = suspended != 0
	l.CodeApproved = codeApproved != 0
	if admission == "" {
		admission = string(AdmissionPending)
	}
	l.Admission = ListingAdmission(admission)
	if running != "" {
		if err := json.Unmarshal([]byte(running), &l.RunningCode); err != nil {
			return nil, err
		}
	}
	return l, nil
}

const listingCols = `app_id,url,payout,owner,state,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,sealed_only,broker_app_id,first_listed_at,created_at,updated_at,refresh_note,admission,admission_by,admission_at,admission_reason,admission_owner,suspended,code,code_note,code_approved,running_code,code_read_at,region,last_checkin_at,last_report_at,checked_at,version`

// How long a reading of the code is depends on the provider, who may be a
// stranger. The brief reads leave RunningCode out: they serve what is asked
// before a signature is verified, and what looks at every provider for one request.
var briefCols = strings.Replace(listingCols, "running_code", "''", 1)

func (s *SQLiteStore) GetListing(ctx context.Context, appID string) (*Listing, error) {
	return s.getListing(ctx, listingCols, appID)
}

func (s *SQLiteStore) GetBriefListing(ctx context.Context, appID string) (*Listing, error) {
	return s.getListing(ctx, briefCols, appID)
}

func (s *SQLiteStore) getListing(ctx context.Context, cols, appID string) (*Listing, error) {
	rows, err := s.query(ctx, `SELECT `+cols+` FROM listings WHERE app_id=?`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	return s.scanListing(rows)
}

func (s *SQLiteStore) ListBriefListings(ctx context.Context) ([]Listing, error) {
	var out []Listing
	err := s.eachListing(ctx, briefCols, func(l Listing) { out = append(out, l) })
	return out, err
}

// EachListing hands over one provider after the other, by app id, because what an
// app has started can be long. visit must not use the store.
func (s *SQLiteStore) EachListing(ctx context.Context, visit func(Listing)) error {
	return s.eachListing(ctx, listingCols, visit)
}

func (s *SQLiteStore) eachListing(ctx context.Context, cols string, visit func(Listing)) error {
	rows, err := s.query(ctx, `SELECT `+cols+` FROM listings ORDER BY app_id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		l, err := s.scanListing(rows)
		if err != nil {
			return err
		}
		visit(*l)
	}
	return rows.Err()
}

const orderCols = `id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at,stop_count,started_at,ordered_by,ordered_by_app,for_key,stop_asked_at,stop_confirmed_at,stop_reason,stop_presses,key_address`

func scanOrder(row interface{ Scan(...any) error }) (*Order, error) {
	o := &Order{}
	err := row.Scan(&o.ID, &o.ProviderAppID, &o.SandboxID, &o.AccountID, &o.PrincipalID, &o.KeyID,
		&o.CPU, &o.MemGB, &o.DiskGB,
		&o.Rate.CPUKSecMicros, &o.Rate.MemGBKSecMicros, &o.Rate.DiskGBKMinMicros,
		&o.State, &o.CreatedAt, &o.UpdatedAt, &o.OpenedAt, &o.ClosedAt, &o.StopCount, &o.StartedAt,
		&o.OrderedBy, &o.OrderedByApp, &o.ForKey, &o.StopAskedAt, &o.StopConfirmedAt, &o.StopReason, &o.StopPresses, &o.KeyAddress)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return o, nil
}

func (s *SQLiteStore) ReplaceProviderSnapshots(ctx context.Context, appID string, snaps []SnapshotSize) (string, error) {
	kept, duplicates, truncated := prepareSnapshots(snaps)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := replaceSnapshotsTx(ctx, tx, appID, kept); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return snapshotNote(duplicates, truncated), nil
}

func (s *SQLiteStore) AllProviderSnapshots(ctx context.Context) (map[string]map[string]SnapshotSize, error) {
	rows, err := s.query(ctx, `SELECT provider_app_id,name,cpu,mem_gb,disk_gb,image_hash FROM provider_snapshots`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]SnapshotSize{}
	for rows.Next() {
		var appID string
		var sn SnapshotSize
		if err := rows.Scan(&appID, &sn.Name, &sn.CPU, &sn.MemGB, &sn.DiskGB, &sn.ImageHash); err != nil {
			return nil, err
		}
		if out[appID] == nil {
			out[appID] = map[string]SnapshotSize{}
		}
		out[appID][sn.Name] = sn
	}
	return out, rows.Err()
}

func (s *SQLiteStore) CreateOrder(ctx context.Context, o *Order) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO orders
		(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,ordered_by,ordered_by_app,for_key,key_address)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.ID, o.ProviderAppID, o.SandboxID, o.AccountID, o.PrincipalID, o.KeyID, o.CPU, o.MemGB, o.DiskGB,
		o.Rate.CPUKSecMicros, o.Rate.MemGBKSecMicros, o.Rate.DiskGBKMinMicros,
		string(o.State), o.CreatedAt, o.UpdatedAt, o.OpenedAt, o.OrderedBy, o.OrderedByApp, o.ForKey, o.KeyAddress); err != nil {
		return wrapUnique(err)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

func (s *SQLiteStore) PlaceOrder(ctx context.Context, o *Order, heldUntil, now int64, forwardBody, payload []byte, keyState KeyState) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if o.OrderedBy != "" {
		if err := s.grantAllowsTx(ctx, tx, o.ForKey, o.OrderedBy, "create", o.KeyID, now); err != nil {
			return err
		}
	}
	if err := s.takeKeyTx(ctx, tx, keyState, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO orders
		(id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,ordered_by,ordered_by_app,for_key,key_address)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.ID, o.ProviderAppID, o.SandboxID, o.AccountID, o.PrincipalID, o.KeyID, o.CPU, o.MemGB, o.DiskGB,
		o.Rate.CPUKSecMicros, o.Rate.MemGBKSecMicros, o.Rate.DiskGBKMinMicros,
		string(o.State), o.CreatedAt, o.UpdatedAt, o.OpenedAt, o.OrderedBy, o.OrderedByApp, o.ForKey, o.KeyAddress); err != nil {
		return wrapUnique(err)
	}
	s.queries.Add(1)
	res, err := tx.ExecContext(ctx, `INSERT INTO order_work_claims(order_id,held_until) VALUES (?,?)
		ON CONFLICT(order_id) DO UPDATE SET held_until=excluded.held_until WHERE order_work_claims.held_until <= ?`,
		o.ID, heldUntil, now)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("order %s is already claimed by another worker", o.ID)
	}
	s.queries.Add(1)
	if _, err := tx.ExecContext(ctx, `INSERT INTO placing_forwards(order_id,provider_app_id,forward_body,payload,updated_at)
		VALUES (?,?,?,?,?)
		ON CONFLICT(order_id) DO UPDATE SET provider_app_id=excluded.provider_app_id,
		forward_body=excluded.forward_body, payload=excluded.payload, updated_at=excluded.updated_at`,
		o.ID, o.ProviderAppID, forwardBody, payload, now); err != nil {
		return err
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

func (s *SQLiteStore) SetOrderOpen(ctx context.Context, id string, sandboxID string, cpu, memGB, diskGB int64, rate appauth.Rate, now int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var heldBy string
	err = tx.QueryRowContext(ctx, `SELECT id FROM orders WHERE sandbox_id=? AND sandbox_id != '' AND id!=? LIMIT 1`, sandboxID, id).Scan(&heldBy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if heldBy != "" {
		return SandboxTakenError{OrderID: heldBy}
	}
	updated, err := func() (bool, error) {
		res, err := tx.ExecContext(ctx, `UPDATE orders SET state=?, sandbox_id=?, cpu=?, mem_gb=?, disk_gb=?,
			cpu_ksec_micros=?, mem_gb_ksec_micros=?, disk_gb_kmin_micros=?,
			opened_at=?, updated_at=?
			WHERE id=? AND state=?`,
			string(OrderOpen), sandboxID, cpu, memGB, diskGB,
			rate.CPUKSecMicros, rate.MemGBKSecMicros, rate.DiskGBKMinMicros, now, now, id, string(OrderPlacing))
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
	deleted, err := s.deletePlacingForwardTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if deleted > 0 {
		s.checkpointWAL(ctx)
	}
	return nil
}

// StopPresses says for each open order of a sandbox how often a stop was asked for.
func (s *SQLiteStore) StopPresses(ctx context.Context, sandboxID string) (map[string]int64, error) {
	rows, err := s.query(ctx, `SELECT id, stop_presses FROM orders WHERE sandbox_id=? AND sandbox_id!='' AND state=?`, sandboxID, string(OrderOpen))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// StartOrder writes a start down and returns the order as it found it, nil when
// it is not open. address is the payer's wallet. What an app placed is started through a grant of the wallet it
// ordered for: grantHeldFor is the key that this grant was found to be for. stopPresses is what StopPresses said when the
// start came in: ErrStoppedSince when a stop has come in after it. The start counts from now; payer may be from a
// call that began before. Until EndStart nothing is forgotten about who paid before.
func (s *SQLiteStore) StartOrder(ctx context.Context, orderID string, payer TripleVerdict, keyState KeyState, address, grantHeldFor string, stopPresses, now int64) (before *Order, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	s.queries.Add(1)
	before, err = scanOrder(tx.QueryRowContext(ctx, `SELECT `+orderCols+` FROM orders WHERE id=? AND state=?`, orderID, string(OrderOpen)))
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if before.OrderedBy != "" {
		if err := s.grantAllowsTx(ctx, tx, before.ForKey, before.OrderedBy, "start", grantHeldFor, now); err != nil {
			return nil, err
		}
	}
	if stopInForce(before) && before.StopPresses != stopPresses {
		return nil, ErrStoppedSince
	}
	if err := s.takeKeyTx(ctx, tx, keyState, now); err != nil {
		return nil, err
	}
	if from := stopCountsFrom(before); stopInForce(before) && from < now {
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, `INSERT INTO order_stops(order_id,counts_from,ended_at) VALUES (?,?,?)`, orderID, from, now); err != nil {
			return nil, err
		}
	}
	s.queries.Add(1)
	if _, err := tx.ExecContext(ctx, `UPDATE orders SET principal_id=?, key_id=?, key_address=?, started_at=?, updated_at=?,
		stop_asked_at=0, stop_confirmed_at=0, stop_reason='' WHERE id=?`,
		payer.PrincipalID, payer.KeyID, address, now, now, orderID); err != nil {
		return nil, wrapUnique(err)
	}
	if err := s.putVerdict(ctx, tx, payer); err != nil {
		return nil, err
	}
	s.startsMu.Lock()
	if s.starts == nil {
		s.starts = map[string]string{}
	}
	s.starts[orderID] = before.KeyID
	s.startsMu.Unlock()
	return before, tx.Commit()
}

// EndStart is called when the provider has answered a start, and a refused one is taken back.
func (s *SQLiteStore) EndStart(orderID string) {
	s.startsMu.Lock()
	defer s.startsMu.Unlock()
	delete(s.starts, orderID)
}

// UndoStart puts the order back as a refused start found it. The stop that the
// start had ended is in force again; one that was asked for while the start was
// under way stays when there was none before. With a stop in force this start
// stays the last one: no report was answered "stop" while it was under way, so
// what ran meanwhile is not free.
//
// What was heard meanwhile about the payer of before was not written for it when nothing else was its. So the next pass
// reads it again, and a wallet is taken for what the last answer about it says: whether its user is the one of before,
// and when that was. The mark of a registered key keeps its age, because one that cannot be read goes on for a day and
// no longer. A key whose wallet is not known gets none: nobody can look it up.
func (s *SQLiteStore) UndoStart(ctx context.Context, before *Order, now int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s.queries.Add(1)
	if _, err := tx.ExecContext(ctx, `UPDATE orders SET principal_id=?2, key_id=?3, key_address=?9, updated_at=?5,
		started_at=CASE WHEN ?6>0 OR stop_asked_at>0 THEN started_at ELSE ?4 END,
		stop_asked_at=CASE WHEN ?6>0 THEN ?6 ELSE stop_asked_at END,
		stop_confirmed_at=CASE WHEN ?7>0 THEN ?7 ELSE stop_confirmed_at END,
		stop_reason=CASE WHEN stop_reason='' THEN ?8 ELSE stop_reason END
		WHERE id=?1`,
		before.ID, before.PrincipalID, before.KeyID, before.StartedAt, now, before.StopAskedAt, before.StopConfirmedAt, before.StopReason,
		before.KeyAddress); err != nil {
		return err
	}
	s.queries.Add(1)
	switch {
	case IsWalletKeyID(before.KeyID):
		_, err = tx.ExecContext(ctx, `UPDATE key_states SET marked_at=?3,
			usable=EXISTS(SELECT 1 FROM last_keys WHERE address=?2 AND key_id=?1),
			written_at=max(written_at, COALESCE((SELECT asked_at FROM last_keys WHERE address=?2 AND key_id=?1), 0))
			WHERE key_id=?1`, before.KeyID, walletRow(walletOf(before.KeyID)), now)
	case before.KeyAddress != "":
		_, err = tx.ExecContext(ctx, `UPDATE key_states SET marked_at=? WHERE key_id=? AND marked_at=0`, now, before.KeyID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// AskStop writes a stop down unless one is in force, and says which of the
// order's stops is in force now.
func (s *SQLiteStore) AskStop(ctx context.Context, orderID string, now int64) (nth int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	s.queries.Add(2)
	if _, err := tx.ExecContext(ctx, `UPDATE orders SET stop_presses=stop_presses+1, updated_at=?1,
		stop_count=stop_count+(stop_asked_at=0),
		stop_confirmed_at=CASE WHEN stop_asked_at=0 THEN 0 ELSE stop_confirmed_at END,
		stop_asked_at=CASE WHEN stop_asked_at=0 THEN ?1 ELSE stop_asked_at END
		WHERE id=?2 AND state=?3`, now, orderID, string(OrderOpen)); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT stop_count FROM orders WHERE id=?`, orderID).Scan(&nth); err != nil {
		return 0, err
	}
	return nth, tx.Commit()
}

// ConfirmStop notes that the provider answered at answeredAt that it took on
// the stop. One that a start has ended meanwhile is not touched.
func (s *SQLiteStore) ConfirmStop(ctx context.Context, orderID string, nth, answeredAt int64) error {
	_, err := s.exec(ctx, `UPDATE orders SET stop_confirmed_at=? WHERE id=? AND stop_count=? AND stop_asked_at>0 AND stop_confirmed_at=0`,
		answeredAt, orderID, nth)
	return err
}

func (s *SQLiteStore) NewestOrderWindowsByAccount(ctx context.Context, accountID string) (map[OrderWindowKey]OrderWindow, error) {
	rows, err := s.query(ctx, `SELECT o.provider_app_id, o.sandbox_id, w.window_start, w.run_secs,
		EXISTS (SELECT 1 FROM usage_windows r WHERE r.provider_app_id = o.provider_app_id AND r.sandbox_id = o.sandbox_id AND r.run_secs > 0
			AND r.window_start > MAX(o.started_at, o.created_at) - 60 AND r.window_start <= MAX(o.started_at, o.created_at) + ?)
		FROM orders o JOIN usage_windows w
		ON w.provider_app_id = o.provider_app_id AND w.sandbox_id = o.sandbox_id
		WHERE o.account_id = ? AND o.state IN (?, ?)
		AND w.window_start = (SELECT MAX(x.window_start) FROM usage_windows x
			WHERE x.provider_app_id = o.provider_app_id AND x.sandbox_id = o.sandbox_id)`,
		comingUpSecs, accountID, string(OrderPlacing), string(OrderOpen))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[OrderWindowKey]OrderWindow{}
	for rows.Next() {
		var w OrderWindow
		if err := rows.Scan(&w.ProviderAppID, &w.SandboxID, &w.WindowStart, &w.RunSecs, &w.RanSince); err != nil {
			return nil, err
		}
		out[OrderWindowKey{ProviderAppID: w.ProviderAppID, SandboxID: w.SandboxID}] = w
	}
	return out, rows.Err()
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
	rows, err := s.query(ctx, `SELECT `+orderCols+` FROM orders WHERE provider_app_id=? AND sandbox_id=? AND sandbox_id != ''`, providerAppID, sandboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	return scanOrder(rows)
}

func (s *SQLiteStore) ListOrdersByAccount(ctx context.Context, accountID string, states ...OrderState) ([]Order, error) {
	where, args := `account_id=?`, []any{accountID}
	if len(states) > 0 {
		where += ` AND state IN (?` + strings.Repeat(`,?`, len(states)-1) + `)`
		for _, st := range states {
			args = append(args, string(st))
		}
	}
	rows, err := s.query(ctx, `SELECT `+orderCols+` FROM orders WHERE `+where+` ORDER BY created_at`, args...)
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

// OpenOrdersOfWallet are the open orders that a wallet made without being a registered key.
func (s *SQLiteStore) OpenOrdersOfWallet(ctx context.Context, address string) ([]Order, error) {
	rows, err := s.query(ctx, `SELECT `+orderCols+` FROM orders WHERE key_address=? AND key_address != '' AND state=?
		AND substr(key_id,1,?)=? ORDER BY created_at`,
		strings.ToLower(address), string(OrderOpen), len(walletKeyPrefix), walletKeyPrefix)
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

func (s *SQLiteStore) PutGrant(ctx context.Context, g Grant) error {
	actions, err := json.Marshal(g.Actions)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, `INSERT INTO grants (owner,grantee,app_id,actions,valid_until,created_at,key_id) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(owner,grantee) DO UPDATE SET app_id=excluded.app_id,actions=excluded.actions,
		valid_until=excluded.valid_until,created_at=excluded.created_at,key_id=excluded.key_id`,
		strings.ToLower(g.Owner), strings.ToLower(g.Grantee), g.AppID, actions, g.ValidUntil, g.CreatedAt, g.KeyID)
	return err
}

func (s *SQLiteStore) grants(ctx context.Context, where string, args ...any) ([]Grant, error) {
	rows, err := s.query(ctx, `SELECT owner,grantee,app_id,actions,valid_until,created_at,key_id FROM grants WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var actions []byte
		if err := rows.Scan(&g.Owner, &g.Grantee, &g.AppID, &actions, &g.ValidUntil, &g.CreatedAt, &g.KeyID); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(actions, &g.Actions); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GetGrant answers nil when there is none.
func (s *SQLiteStore) GetGrant(ctx context.Context, owner, grantee string) (*Grant, error) {
	found, err := s.grants(ctx, `owner=? AND grantee=?`, strings.ToLower(owner), strings.ToLower(grantee))
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return &found[0], nil
}

func (s *SQLiteStore) GrantsOfOwner(ctx context.Context, owner string) ([]Grant, error) {
	return s.grants(ctx, `owner=? ORDER BY created_at`, strings.ToLower(owner))
}

// grantAllowsTx looks at the grant once more in the transaction that writes what
// it is needed for: a request can take minutes, and once a revocation is answered
// nothing is ordered through the grant any more. No grant for it, or one that was
// given while another key paid, is ErrNoGrant.
func (s *SQLiteStore) grantAllowsTx(ctx context.Context, tx *sql.Tx, owner, grantee, action, keyID string, now int64) error {
	s.queries.Add(1)
	var raw []byte
	grant := Grant{Owner: strings.ToLower(owner), Grantee: strings.ToLower(grantee)}
	err := tx.QueryRowContext(ctx, `SELECT actions,valid_until,key_id FROM grants WHERE owner=? AND grantee=?`, grant.Owner, grant.Grantee).Scan(&raw, &grant.ValidUntil, &grant.KeyID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoGrant
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &grant.Actions); err != nil {
		return err
	}
	if grant.Ended(now) || !slices.Contains(grant.Actions, action) || !grant.HoldsFor(keyID) {
		return ErrNoGrant
	}
	return nil
}

func (s *SQLiteStore) DeleteGrant(ctx context.Context, owner, grantee string) (bool, error) {
	res, err := s.exec(ctx, `DELETE FROM grants WHERE owner=? AND grantee=?`, strings.ToLower(owner), strings.ToLower(grantee))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SQLite uses the two partial indexes only for a query that repeats their
// condition: without `ordered_by != ”` these read every order there is.
const (
	granteeKnownSQL = `SELECT EXISTS(SELECT 1 FROM grants WHERE grantee=?)
		OR EXISTS(SELECT 1 FROM orders WHERE ordered_by != '' AND ordered_by=?)`
	findOrderByOrdererSQL = `SELECT ` + orderCols + ` FROM orders WHERE ordered_by != '' AND ordered_by=? AND sandbox_id=?
		ORDER BY state='` + string(OrderAbandoned) + `', created_at DESC LIMIT 1`
	orderedForCond = `ordered_by != '' AND ordered_by=? AND for_key=?`
)

// GranteeKnown: somebody allowed this address to order, or it has ordered.
func (s *SQLiteStore) GranteeKnown(ctx context.Context, grantee string) (bool, error) {
	grantee = strings.ToLower(grantee)
	rows, err := s.query(ctx, granteeKnownSQL, grantee, grantee)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var known bool
	if rows.Next() {
		if err := rows.Scan(&known); err != nil {
			return false, err
		}
	}
	return known, rows.Err()
}

// FindOrderByOrderer finds the order of a sandbox an app created for a key,
// also when it is closed by now. A provider chooses its ids itself and can name
// one that runs elsewhere, which an abandoned order keeps: that one comes last.
func (s *SQLiteStore) FindOrderByOrderer(ctx context.Context, orderer, sandboxID string) (*Order, error) {
	rows, err := s.query(ctx, findOrderByOrdererSQL, strings.ToLower(orderer), sandboxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	return scanOrder(rows)
}

// OpenOrdersFor are the open orders an app placed for a key.
func (s *SQLiteStore) OpenOrdersFor(ctx context.Context, orderer, forKey string) ([]Order, error) {
	rows, err := s.query(ctx, `SELECT `+orderCols+` FROM orders WHERE `+orderedForCond+` AND state=? ORDER BY created_at`,
		strings.ToLower(orderer), strings.ToLower(forKey), string(OrderOpen))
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
	accountID, principalID, keyID := "", "", ""
	var micros int64
	for _, it := range accountItems {
		accountID, principalID, keyID = it.AccountID, it.PrincipalID, it.KeyID
		micros += it.AmountMicros
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
		VALUES (?,?,?,?,?,?,?,?,strftime('%s','now'))`,
		providerAppID, sandboxID, windowStart, accountID, principalID, keyID, micros, itemsJSON); err != nil {
		return wrapUnique(err)
	}
	return tx.Commit()
}

func (s *SQLiteStore) scanPendingOutbox(rows *sql.Rows) ([]OutboxEntry, error) {
	defer rows.Close()
	var out []OutboxEntry
	for rows.Next() {
		e := OutboxEntry{}
		var itemsJSON []byte
		var accountID string
		if err := rows.Scan(&e.Seq, &e.ProviderAppID, &e.SandboxID, &e.WindowStart, &accountID, &itemsJSON, &e.Attempts); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(itemsJSON, &e.Items); err != nil {
			return nil, err
		}
		for i := range e.Items {
			e.Items[i].SKU = strings.TrimPrefix(e.Items[i].SKU, olderSKUPrefix)
		}
		if accountID == "" && len(e.Items) > 0 {
			accountID = e.Items[0].AccountID
		}
		e.AccountID = accountID
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) PendingOutbox(ctx context.Context, limit int) ([]OutboxEntry, error) {
	rows, err := s.query(ctx, `SELECT seq,provider_app_id,sandbox_id,window_start,account_id,items_json,attempts
		FROM account_outbox WHERE sent_at=0 AND never_resend=0 ORDER BY seq LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return s.scanPendingOutbox(rows)
}

// It looks each account up in the index, and never at all of its minutes.
const pendingOutboxAccountsQuery = `WITH RECURSIVE a(id) AS (
	SELECT MIN(account_id) FROM account_outbox INDEXED BY account_outbox_due WHERE sent_at=0 AND never_resend=0 AND account_id>''
	UNION ALL
	SELECT (SELECT MIN(o.account_id) FROM account_outbox AS o INDEXED BY account_outbox_due
		WHERE o.sent_at=0 AND o.never_resend=0 AND o.account_id>a.id) FROM a WHERE a.id IS NOT NULL)
	SELECT a.id,
	COALESCE((SELECT o.window_start FROM account_outbox AS o INDEXED BY account_outbox_due
		WHERE o.sent_at=0 AND o.never_resend=0 AND o.account_id=a.id AND o.window_start>=?1 AND o.next_try_at<=?2 ORDER BY o.window_start LIMIT 1),0),
	EXISTS(SELECT 1 FROM account_outbox AS o INDEXED BY account_outbox_due
		WHERE o.sent_at=0 AND o.never_resend=0 AND o.account_id=a.id AND o.window_start<?1 AND o.next_try_at<=?2)
	FROM a WHERE a.id IS NOT NULL`

func (s *SQLiteStore) PendingOutboxAccounts(ctx context.Context, taken, now int64) ([]AccountBacklog, error) {
	rows, err := s.query(ctx, pendingOutboxAccountsQuery, taken, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccountBacklog
	for rows.Next() {
		var backlog AccountBacklog
		if err := rows.Scan(&backlog.AccountID, &backlog.Oldest, &backlog.TooOld); err != nil {
			return nil, err
		}
		if backlog.Oldest > 0 || backlog.TooOld {
			out = append(out, backlog)
		}
	}
	return out, rows.Err()
}

func (s *SQLiteStore) PendingOutboxForAccount(ctx context.Context, accountID string, after OutboxPlace, before, now int64, limit int) ([]OutboxEntry, error) {
	rows, err := s.query(ctx, `SELECT seq,provider_app_id,sandbox_id,window_start,account_id,items_json,attempts
		FROM account_outbox WHERE sent_at=0 AND never_resend=0 AND next_try_at<=? AND account_id=? AND (window_start,seq)>(?,?) AND window_start<?
		ORDER BY window_start,seq LIMIT ?`,
		now, accountID, after.WindowStart, after.Seq, before, limit)
	if err != nil {
		return nil, err
	}
	return s.scanPendingOutbox(rows)
}

const waitingChargesTold = `SELECT COUNT(DISTINCT account_id), COALESCE(SUM(minutes),0),
	COALESCE((SELECT MIN(created_at) FROM account_outbox INDEXED BY account_outbox_waiting_first
		WHERE sent_at=0 AND never_resend=0 AND resend=0 AND account_id!='' AND item_held=0),0)
	FROM waiting_sums WHERE account_id!=''`

func (s *SQLiteStore) PendingOutboxWaiting(ctx context.Context) (WaitingCharges, error) {
	rows, err := s.query(ctx, waitingChargesTold)
	if err != nil {
		return WaitingCharges{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return WaitingCharges{}, rows.Err()
	}
	var w WaitingCharges
	if err := rows.Scan(&w.Accounts, &w.Minutes, &w.Since); err != nil {
		return WaitingCharges{}, err
	}
	return w, rows.Err()
}

var resendBatchRows = 500

const resendPickTaken = `SELECT w.taken_at, w.rowid, w.provider_app_id, w.sandbox_id, w.window_start, w.account_items, w.refused_items
	FROM usage_windows AS w INDEXED BY usage_windows_taken_since
	WHERE (w.taken_at, w.rowid)>(?1, ?2)
	ORDER BY w.taken_at, w.rowid LIMIT ?3`

const resendSinceMargin int64 = 600

type resendPickRow struct {
	takenAt, row      int64
	provider, sandbox string
	window            int64
	items, refused    []byte
}

func (s *SQLiteStore) resendPickRows(ctx context.Context, takenAt, row int64, limit int) ([]resendPickRow, error) {
	rows, err := s.query(ctx, resendPickTaken, takenAt, row, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []resendPickRow
	for rows.Next() {
		var r resendPickRow
		if err := rows.Scan(&r.takenAt, &r.row, &r.provider, &r.sandbox, &r.window, &r.items, &r.refused); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ResendUsage makes every minute wait again whose charge was taken at or after
// since less resendSinceMargin, whenever it began, without the items that were
// refused, in batches of one transaction each. A minute that goes out again
// already is asked for whole once more: what of it was answered is not in its
// row any more. No pass may settle a minute while this goes on: that moves the
// minute to the end of the walk.
func (s *SQLiteStore) ResendUsage(ctx context.Context, since int64) (int64, error) {
	var total int64
	takenAt, row := since-resendSinceMargin, int64(-1)
	for {
		if err := s.cleanStatement(); err != nil {
			return total, err
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
		batch, err := s.resendPickRows(ctx, takenAt, row, resendBatchRows)
		if err != nil || len(batch) == 0 {
			return total, err
		}
		n, err := s.resendWriteRows(ctx, batch)
		total += n
		if err != nil {
			return total, err
		}
		takenAt, row = batch[len(batch)-1].takenAt, batch[len(batch)-1].row
	}
}

// resendWriteRows: a row whose minute still waits in part goes on being one
// that waits, with the money that waits. Its settled items only come along.
func (s *SQLiteStore) resendWriteRows(ctx context.Context, batch []resendPickRow) (int64, error) {
	values := make([]string, 0, len(batch))
	args := make([]any, 0, len(batch)*6)
	var written int64
	for _, r := range batch {
		var items []AccountItem
		if len(r.items) > 0 && string(r.items) != "[]" && string(r.items) != "null" {
			if err := json.Unmarshal(r.items, &items); err != nil {
				return 0, err
			}
		}
		refused := map[string]bool{}
		if len(r.refused) > 0 && string(r.refused) != "[]" && string(r.refused) != "null" {
			var ids []string
			if err := json.Unmarshal(r.refused, &ids); err != nil {
				return 0, err
			}
			for _, id := range ids {
				refused[id] = true
			}
		}
		kept := items[:0]
		for _, it := range items {
			if refused[it.EventID] {
				continue
			}
			kept = append(kept, it)
		}
		if len(kept) == 0 {
			continue
		}
		keptJSON, err := json.Marshal(kept)
		if err != nil {
			return 0, err
		}
		var micros int64
		for _, it := range kept {
			micros += it.AmountMicros
		}
		values = append(values, "(?,?,?,?,?,?,?,?,strftime('%s','now'),1)")
		args = append(args, r.provider, r.sandbox, r.window, kept[0].AccountID, kept[0].PrincipalID, kept[0].KeyID, micros, keptJSON)
		written++
	}
	if written == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	s.queries.Add(1)
	if _, err := tx.ExecContext(ctx, `INSERT INTO account_outbox
		(provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at,resend)
		VALUES `+strings.Join(values, ",")+
		` ON CONFLICT(provider_app_id,sandbox_id,window_start) DO UPDATE SET
		account_id=excluded.account_id, principal_id=excluded.principal_id, key_id=excluded.key_id,
		micros=CASE WHEN sent_at=0 AND never_resend=0 AND resend=0 THEN micros ELSE excluded.micros END,
		resend=NOT (sent_at=0 AND never_resend=0 AND resend=0),
		items_json=excluded.items_json, next_try_at=0, sent_at=0, never_resend=0`, args...); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return written, nil
}

type takenItem struct {
	E string `json:"e"`
	T int64  `json:"t"`
}

type outcomeRow struct {
	seq               int64
	provider, sandbox string
	window            int64
	account           string
	items             []AccountItem
	resend            bool
	held              bool
}

func (r outcomeRow) accountOf() string {
	if r.account != "" {
		return r.account
	}
	if len(r.items) > 0 {
		return r.items[0].AccountID
	}
	return ""
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func (s *SQLiteStore) outcomeRows(ctx context.Context, tx *sql.Tx, results []OutboxResult) (map[int64]outcomeRow, error) {
	if len(results) == 0 {
		return nil, nil
	}
	seqs := make([]any, len(results))
	for i, res := range results {
		seqs[i] = res.Seq
	}
	s.queries.Add(1)
	rows, err := tx.QueryContext(ctx, `SELECT seq, provider_app_id, sandbox_id, window_start, account_id, items_json, resend, item_held
		FROM account_outbox WHERE seq IN (?`+strings.Repeat(",?", len(seqs)-1)+`)`, seqs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]outcomeRow{}
	for rows.Next() {
		var r outcomeRow
		var itemsJSON []byte
		var held int64
		if err := rows.Scan(&r.seq, &r.provider, &r.sandbox, &r.window, &r.account, &itemsJSON, &r.resend, &held); err != nil {
			return nil, err
		}
		r.held = held != 0
		if err := json.Unmarshal(itemsJSON, &r.items); err != nil {
			return nil, err
		}
		out[r.seq] = r
	}
	return out, rows.Err()
}

// MarkOutboxOutcomes stores what one answer of the account service says, all of
// it or nothing: the verdicts, whose remainder has these items' charges off
// already, and what became of the items. An item is settled once: a taken one
// is kept with its minute, a refused one too and its spend comes off, and
// neither is in the row any more. What is left in the row goes out again. An
// item that had been taken before only came along because the service was
// restored: whatever the answer says of it this time changes no total.
func (s *SQLiteStore) MarkOutboxOutcomes(ctx context.Context, results []OutboxResult, verdicts []TripleVerdict, now int64) error {
	if len(results) == 0 && len(verdicts) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, tv := range verdicts {
		if err := s.putVerdict(ctx, tx, tv); err != nil {
			return err
		}
	}
	rows, err := s.outcomeRows(ctx, tx, results)
	if err != nil {
		return err
	}
	spend := map[[2]string]int64{}
	heldOfCall := map[string][]int64{}
	heldSoon := map[string]int64{}
	releasedAccounts := map[string]bool{}
	for _, res := range results {
		row, ok := rows[res.Seq]
		if !ok {
			continue
		}
		answered := map[string]bool{}
		for _, id := range res.TakenIDs {
			answered[id] = true
		}
		for _, id := range res.RefusedIDs {
			answered[id] = true
		}
		var left []AccountItem
		for _, it := range row.items {
			if !answered[it.EventID] {
				left = append(left, it)
			}
		}
		m, err := s.mergeOutcomesTx(ctx, tx, row, res, len(left) > 0, now)
		if err != nil {
			return err
		}
		account := row.accountOf()
		if len(res.HeldIDs) > 0 {
			heldOfCall[account] = append(heldOfCall[account], res.Seq)
			if _, seen := heldSoon[account]; !seen {
				heldSoon[account] = res.TryAgainSoon
			}
		}
		if row.held && len(res.TakenIDs) > 0 && len(res.HeldIDs) == 0 {
			releasedAccounts[account] = true
		}
		if len(left) > 0 {
			var micros int64
			for _, it := range left {
				if row.resend || !m.takenBefore[it.EventID] {
					micros += it.AmountMicros
				}
			}
			leftJSON, err := json.Marshal(left)
			if err != nil {
				return err
			}
			s.queries.Add(1)
			if _, err := tx.ExecContext(ctx, `UPDATE account_outbox SET items_json=?, micros=?, next_try_at=?, item_held=? WHERE seq=?`,
				leftJSON, micros, res.TryAgain, b2i(len(res.HeldIDs) > 0), res.Seq); err != nil {
				return err
			}
		} else {
			sentAt := now
			if m.anyRefused && !m.anyTaken {
				sentAt = 0
			}
			s.queries.Add(1)
			// The items of a settled row are kept with their minute.
			if _, err := tx.ExecContext(ctx, `UPDATE account_outbox SET sent_at=?, never_resend=?, items_json='[]', item_held=0 WHERE seq=?`,
				sentAt, m.anyRefused, res.Seq); err != nil {
				return err
			}
		}
		day := time.Unix(row.window, 0).UTC().Format("2006-01-02")
		for _, it := range row.items {
			if m.refusedNow[it.EventID] {
				spend[[2]string{it.AccountID, day}] -= it.AmountMicros
			}
		}
	}
	if err := s.releaseHeldRowsTx(ctx, tx, releasedAccounts, heldOfCall, now); err != nil {
		return err
	}
	if err := s.dueOldestHeldTx(ctx, tx, heldSoon); err != nil {
		return err
	}
	for _, k := range sortedSpendKeys(spend) {
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, `UPDATE account_spend SET micros=micros+? WHERE account_id=? AND day=?`,
			spend[k], k[0], k[1]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// releaseHeldRowsTx: an answer that settles an item of a row that was held,
// without holding an item of that row, says that the operator has begun to
// release. The account's other held minutes stop counting against the money
// and go out at once, except those that the same answer holds again. A row
// that only goes out again after a restore counts in no sum anyway: for it
// this is only the turn.
const releaseHeldRowsStmt = `UPDATE account_outbox
	SET micros=CASE WHEN resend=0 THEN 0 ELSE micros END, next_try_at=?1
	WHERE account_id=?2 AND item_held=1 AND sent_at=0 AND never_resend=0`

func (s *SQLiteStore) releaseHeldRowsTx(ctx context.Context, tx *sql.Tx, released map[string]bool, heldOfCall map[string][]int64, now int64) error {
	for account := range released {
		heldSeqs := heldOfCall[account]
		where := ""
		args := []any{now, account}
		if len(heldSeqs) > 0 {
			ph := make([]string, len(heldSeqs))
			for i, seq := range heldSeqs {
				ph[i] = "?"
				args = append(args, seq)
			}
			where = " AND seq NOT IN (" + strings.Join(ph, ",") + ")"
		}
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, releaseHeldRowsStmt+where, args...); err != nil {
			return err
		}
	}
	return nil
}

// dueOldestHeldTx: while an account has held minutes, the oldest of them is
// due in every pass, half a minute after the call began; the others keep
// their ten minutes.
const dueOldestHeldStmt = `UPDATE account_outbox SET next_try_at=?1
	WHERE account_id=?2 AND item_held=1 AND sent_at=0 AND never_resend=0 AND next_try_at>?1
	AND (window_start,seq)=(SELECT window_start,seq FROM account_outbox
		WHERE account_id=?2 AND item_held=1 AND sent_at=0 AND never_resend=0
		ORDER BY window_start, seq LIMIT 1)`

func (s *SQLiteStore) dueOldestHeldTx(ctx context.Context, tx *sql.Tx, heldSoon map[string]int64) error {
	for account, soon := range heldSoon {
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, dueOldestHeldStmt, soon, account); err != nil {
			return err
		}
	}
	return nil
}

type mergedOutcomes struct {
	takenBefore map[string]bool // settled by an earlier answer
	refusedNow  map[string]bool // refused for good by this one
	anyTaken    bool
	anyRefused  bool
}

func idsOf(raw []byte) ([]string, error) {
	var ids []string
	if len(raw) == 0 {
		return nil, nil
	}
	err := json.Unmarshal(raw, &ids)
	return ids, err
}

// mergeOutcomesTx keeps the outcomes with the minute. more says that a part of
// it still waits. A minute that only goes out again keeps when it was taken,
// for the next time the service is restored, and nothing else.
func (s *SQLiteStore) mergeOutcomesTx(ctx context.Context, tx *sql.Tx, row outcomeRow, res OutboxResult, more bool, now int64) (mergedOutcomes, error) {
	m := mergedOutcomes{takenBefore: map[string]bool{}, refusedNow: map[string]bool{}}
	if row.resend {
		m.anyTaken, m.anyRefused = len(res.TakenIDs) > 0, len(res.RefusedIDs) > 0
		if m.anyTaken {
			s.queries.Add(1)
			if _, err := tx.ExecContext(ctx, `UPDATE usage_windows SET taken_at=MAX(taken_at,?)
				WHERE provider_app_id=? AND sandbox_id=? AND window_start=?`, now, row.provider, row.sandbox, row.window); err != nil {
				return m, err
			}
		}
		return m, nil
	}
	s.queries.Add(1)
	var charged, takenAt int64
	var refusedJSON, takenJSON []byte
	err := tx.QueryRowContext(ctx, `SELECT charged, taken_at, refused_items, taken_items FROM usage_windows
		WHERE provider_app_id=? AND sandbox_id=? AND window_start=?`, row.provider, row.sandbox, row.window).
		Scan(&charged, &takenAt, &refusedJSON, &takenJSON)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return m, err
	}
	kept := err == nil
	refused, err := idsOf(refusedJSON)
	if err != nil {
		return m, err
	}
	taken := []takenItem{}
	if len(takenJSON) > 0 {
		if err := json.Unmarshal(takenJSON, &taken); err != nil {
			return m, err
		}
	}
	for _, it := range taken {
		m.takenBefore[it.E] = true
	}
	known := map[string]bool{}
	for _, id := range refused {
		known[id] = true
	}
	for _, id := range res.RefusedIDs {
		if m.takenBefore[id] || known[id] {
			continue
		}
		known[id], m.refusedNow[id] = true, true
		refused = append(refused, id)
	}
	// A minute settled by one answer needs no list: all but the refused were taken.
	if more || len(taken) > 0 {
		for _, id := range res.TakenIDs {
			if !m.takenBefore[id] {
				taken = append(taken, takenItem{E: id, T: now})
			}
		}
	}
	if len(res.TakenIDs) > 0 {
		takenAt = max(takenAt, now)
	}
	m.anyTaken, m.anyRefused = takenAt > 0, len(refused) > 0
	if !kept {
		return m, nil
	}
	if !more && m.anyTaken {
		charged = 1
	}
	refusedOut, err := json.Marshal(append([]string{}, refused...))
	if err != nil {
		return m, err
	}
	takenOut, err := json.Marshal(taken)
	if err != nil {
		return m, err
	}
	s.queries.Add(1)
	_, err = tx.ExecContext(ctx, `UPDATE usage_windows SET charged=?, taken_at=?, refused_items=?, taken_items=?
		WHERE provider_app_id=? AND sandbox_id=? AND window_start=?`,
		charged, takenAt, refusedOut, takenOut, row.provider, row.sandbox, row.window)
	return m, err
}

func (s *SQLiteStore) AccountSpendSince(ctx context.Context, accountID, sinceDay string) (map[string]int64, error) {
	rows, err := s.query(ctx, `SELECT day, micros FROM account_spend WHERE account_id=? AND day>=?`, accountID, sinceDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var day string
		var micros int64
		if err := rows.Scan(&day, &micros); err != nil {
			return nil, err
		}
		out[day] = micros
	}
	return out, rows.Err()
}

func (s *SQLiteStore) SetTripleVerdict(ctx context.Context, tv TripleVerdict) error {
	return s.putVerdict(ctx, s.db, tv)
}

func (s *SQLiteStore) SetTripleVerdicts(ctx context.Context, tvs []TripleVerdict) error {
	if len(tvs) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, tv := range tvs {
		if err := s.putVerdict(ctx, tx, tv); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// putVerdict is the one way a verdict gets into the database, in a transaction of the caller or by itself. An answer does
// not replace a newer one: only one whose call began after the stored one was written, otherwise the larger cursor and,
// with equal cursors, the later beginning; with equal beginnings the one that arrives replaces. An answer thrown away
// leaves the stored one and marks the key when only one of the two has a cursor.
func (s *SQLiteStore) putVerdict(ctx context.Context, q sqlExecer, tv TripleVerdict) error {
	scopes := []byte("[]")
	if len(tv.Scopes) > 0 {
		var err error
		if scopes, err = json.Marshal(tv.Scopes); err != nil {
			return err
		}
	}
	s.queries.Add(1)
	res, err := q.ExecContext(ctx, `INSERT INTO triple_verdicts(account_id,principal_id,key_id,serve,reason,payer_id,scopes,refreshed_at,written_at,cursor)
		VALUES (?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(account_id,principal_id,key_id) DO UPDATE SET
		serve=excluded.serve, reason=excluded.reason, payer_id=excluded.payer_id, scopes=excluded.scopes,
		refreshed_at=excluded.refreshed_at, written_at=excluded.written_at, cursor=excluded.cursor
		WHERE `+newestAnswerReplaces(`triple_verdicts`),
		tv.AccountID, tv.PrincipalID, tv.KeyID, boolInt(tv.Serve), tv.Reason, tv.PayerID, string(scopes), tv.RefreshedAt, tv.WrittenAt, tv.Cursor)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return s.markThrownAway(ctx, q, tv.WrittenAt, tv.KeyID,
			`SELECT 1 FROM triple_verdicts tv WHERE tv.account_id=? AND tv.principal_id=? AND tv.key_id=? AND (tv.cursor=0) != (?=0)`,
			tv.AccountID, tv.PrincipalID, tv.KeyID, tv.Cursor)
	}
	return nil
}

func (s *SQLiteStore) markThrownAway(ctx context.Context, q sqlExecer, at int64, keyID, existsQuery string, args ...any) error {
	if keyID == "" {
		return nil
	}
	markArgs := append([]any{at, keyID}, args...)
	_, err := q.ExecContext(ctx, `UPDATE key_states SET marked_at=max(marked_at, ?1) WHERE key_id=?2 AND EXISTS(`+existsQuery+`)`, markArgs...)
	return err
}

// newestAnswerReplaces is the one condition, in SQL, that decides whether an answer replaces the stored one. Both
// tables carry it: refreshed_at is when the call of the answer began, written_at when it was stored, cursor the place of
// the feed the answer was read before. An answer whose call began after the stored one was written replaces it; two that
// were under way at the same time are decided by their cursors, and only when both have one.
func newestAnswerReplaces(table string) string {
	return `excluded.refreshed_at > ` + table + `.written_at
		OR ((excluded.cursor != 0) = (` + table + `.cursor != 0) AND
			(excluded.cursor > ` + table + `.cursor
			OR (excluded.cursor = ` + table + `.cursor AND excluded.refreshed_at >= ` + table + `.refreshed_at)))`
}

func scanTripleVerdicts(rows *sql.Rows) ([]TripleVerdict, error) {
	defer rows.Close()
	var out []TripleVerdict
	for rows.Next() {
		tv := TripleVerdict{}
		var serve int64
		var scopes string
		if err := rows.Scan(&tv.AccountID, &tv.PrincipalID, &tv.KeyID, &serve, &tv.Reason, &tv.PayerID, &scopes, &tv.RefreshedAt, &tv.WrittenAt, &tv.Cursor); err != nil {
			return nil, err
		}
		tv.Serve = serve != 0
		if err := json.Unmarshal([]byte(scopes), &tv.Scopes); err != nil {
			return nil, err
		}
		out = append(out, tv)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) TripleVerdicts(ctx context.Context) ([]TripleVerdict, error) {
	rows, err := s.query(ctx, `SELECT account_id,principal_id,key_id,serve,reason,payer_id,scopes,refreshed_at,written_at,cursor FROM triple_verdicts`)
	if err != nil {
		return nil, err
	}
	return scanTripleVerdicts(rows)
}

func (s *SQLiteStore) AbandonPlacing(ctx context.Context, orderID string, now int64) error {
	return s.abandonPlacingTx(ctx, orderID, now, "", "", nil)
}

func (s *SQLiteStore) AbandonPlacingWithDelete(ctx context.Context, orderID string, now int64, providerAppID, sandboxID string, payload []byte) error {
	return s.abandonPlacingTx(ctx, orderID, now, providerAppID, sandboxID, payload)
}

func (s *SQLiteStore) abandonPlacingTx(ctx context.Context, orderID string, now int64, providerAppID, sandboxID string, payload []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current string
	err = tx.QueryRowContext(ctx, `SELECT state FROM orders WHERE id=?`, orderID).Scan(&current)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	if !StateMovesForward(OrderState(current), OrderAbandoned) {
		return ErrBackwardState
	}
	retainID := ""
	if sandboxID != "" && providerAppID != "" {
		var clash string
		qerr := tx.QueryRowContext(ctx, `SELECT id FROM orders WHERE provider_app_id=? AND sandbox_id=? AND sandbox_id != '' AND id!=? LIMIT 1`,
			providerAppID, sandboxID, orderID).Scan(&clash)
		if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return qerr
		}
		if clash == "" {
			retainID = sandboxID
		}
	}
	if _, _, err := s.enqueueDeleteTx(ctx, tx, orderID, providerAppID, sandboxID, payload, now); err != nil {
		return err
	}
	s.queries.Add(1)
	if _, err := tx.ExecContext(ctx, `UPDATE orders SET state=?, updated_at=?, closed_at=?, sandbox_id=COALESCE(nullif(?,''), sandbox_id) WHERE id=? AND state=?`,
		string(OrderAbandoned), now, now, retainID, orderID, current); err != nil {
		return wrapUnique(err)
	}
	deleted, err := s.deletePlacingForwardTx(ctx, tx, orderID)
	if err != nil {
		return err
	}
	s.queries.Add(1)
	if _, err := tx.ExecContext(ctx, `DELETE FROM order_work_claims WHERE order_id=?`, orderID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if deleted > 0 {
		s.checkpointWAL(ctx)
	}
	return nil
}

func (s *SQLiteStore) enqueueDeleteTx(ctx context.Context, tx *sql.Tx, orderID, providerAppID, sandboxID string, payload []byte, now int64) (int64, int64, error) {
	if sandboxID == "" {
		return 0, 0, nil
	}
	s.queries.Add(1)
	_, err := tx.ExecContext(ctx, `INSERT INTO provider_deletes
		(order_id,provider_app_id,sandbox_id,payload,attempts,created_at,next_try_at)
		SELECT ?,?,?,?,?,?,? WHERE NOT EXISTS
		(SELECT 1 FROM provider_deletes WHERE order_id=? AND sandbox_id=?)
		AND NOT EXISTS
		(SELECT 1 FROM orders WHERE provider_app_id=? AND sandbox_id=? AND sandbox_id != '' AND state=? AND id!=?)`,
		orderID, providerAppID, sandboxID, payload, int64(0), now, now,
		orderID, sandboxID, providerAppID, sandboxID, string(OrderOpen), orderID)
	if err != nil {
		return 0, 0, wrapUnique(err)
	}
	var id, attempts int64
	qerr := tx.QueryRowContext(ctx, `SELECT id, attempts FROM provider_deletes
		WHERE order_id=? AND provider_app_id=? AND sandbox_id=? AND done=0 LIMIT 1`,
		orderID, providerAppID, sandboxID).Scan(&id, &attempts)
	if qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
		return 0, 0, qerr
	}
	return id, attempts, nil
}

func (s *SQLiteStore) PendingDeleteForAccount(ctx context.Context, accountID, sandboxID string) (bool, error) {
	rows, err := s.query(ctx, `SELECT 1 FROM provider_deletes pd JOIN orders o ON o.id = pd.order_id
		WHERE pd.done=0 AND pd.sandbox_id=? AND o.account_id=? LIMIT 1`, sandboxID, accountID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

const openOrderPayersQuery = `SELECT o.account_id, o.principal_id, o.key_id, o.key_address,
		COALESCE(tv.refreshed_at, 0), COALESCE(ks.refreshed_at, 0), COALESCE(ks.marked_at, 0), COALESCE(ks.written_at, 0)
		FROM orders o
		LEFT JOIN triple_verdicts tv
		ON tv.account_id=o.account_id AND tv.principal_id=o.principal_id AND tv.key_id=o.key_id
		LEFT JOIN key_states ks ON ks.key_id = o.key_id
		WHERE o.state IN (?,?)
		ORDER BY COALESCE(ks.refreshed_at, 0) ASC`

func (s *SQLiteStore) OpenOrderPayers(ctx context.Context) ([]payer, error) {
	rows, err := s.query(ctx, openOrderPayersQuery, string(OrderPlacing), string(OrderOpen))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []payer
	for rows.Next() {
		var p payer
		if err := rows.Scan(&p.account, &p.principal, &p.key, &p.address, &p.refreshedAt, &p.keyAt, &p.markedAt, &p.keyReadAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) FeedCursor(ctx context.Context) (string, error) {
	rows, err := s.query(ctx, `SELECT cursor FROM feed_state WHERE id=1`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", nil
	}
	var cursor string
	if err := rows.Scan(&cursor); err != nil {
		return "", err
	}
	return cursor, rows.Err()
}

func (s *SQLiteStore) SetFeedCursor(ctx context.Context, cursor string) error {
	_, err := s.exec(ctx, `INSERT INTO feed_state(id,cursor) VALUES (1,?)
		ON CONFLICT(id) DO UPDATE SET cursor=excluded.cursor`, cursor)
	return err
}

const payersOfOrdersQuery = `SELECT o.account_id, o.principal_id, o.key_id, o.key_address
	FROM orders o WHERE o.state IN (?,?)
	ORDER BY o.id`

const markKeySQL = `INSERT INTO key_states(key_id,usable,expires_at,refreshed_at,written_at,cursor,marked_at)
	VALUES (?,1,0,0,0,0,?)
	ON CONFLICT(key_id) DO UPDATE SET marked_at=max(key_states.marked_at, excluded.marked_at)`

// MoveFeedCursor is the feed's one transaction: the place moves and the keys the events name are
// marked so that a payer whose reading fails is read again even after a restart. After the place was
// lost every key of an order that is placing or open counts as never looked up; nobody is marked.
func (s *SQLiteStore) MoveFeedCursor(ctx context.Context, place, next string, at int64, lost bool, events []AccountEvent) ([]payer, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	s.queries.Add(1)
	rows, err := tx.QueryContext(ctx, payersOfOrdersQuery, string(OrderPlacing), string(OrderOpen))
	if err != nil {
		return nil, err
	}
	var named []payer
	for rows.Next() {
		var p payer
		if err := rows.Scan(&p.account, &p.principal, &p.key, &p.address); err != nil {
			rows.Close()
			return nil, err
		}
		if lost || slices.ContainsFunc(events, func(ev AccountEvent) bool { return eventNamesPayer(ev, p) }) {
			named = append(named, p)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if lost {
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, `UPDATE key_states SET refreshed_at=0 WHERE key_id IN
			(SELECT o.key_id FROM orders o WHERE o.state IN (?,?))`, string(OrderPlacing), string(OrderOpen)); err != nil {
			return nil, err
		}
	} else {
		for _, p := range named {
			if p.key == "" {
				continue
			}
			s.queries.Add(1)
			if _, err := tx.ExecContext(ctx, markKeySQL, p.key, at); err != nil {
				return nil, err
			}
		}
	}
	if next != "" && next != place {
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, `INSERT INTO feed_state(id,cursor) VALUES (1,?)
			ON CONFLICT(id) DO UPDATE SET cursor=excluded.cursor`, next); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return onePerTriple(named), nil
}

func (s *SQLiteStore) SetKeyState(ctx context.Context, k KeyState) error {
	return s.storeKeyState(ctx, s.db, k)
}

func (s *SQLiteStore) storeKeyState(ctx context.Context, q sqlExecer, k KeyState) error {
	s.queries.Add(1)
	res, err := q.ExecContext(ctx, `INSERT INTO key_states(key_id,usable,expires_at,refreshed_at,written_at,cursor)
		VALUES (?,?,?,?,?,?)
		ON CONFLICT(key_id) DO UPDATE SET usable=excluded.usable, expires_at=excluded.expires_at,
		refreshed_at=excluded.refreshed_at, written_at=excluded.written_at, cursor=excluded.cursor,
		marked_at=CASE WHEN excluded.refreshed_at >= key_states.marked_at THEN 0 ELSE key_states.marked_at END
		WHERE `+newestAnswerReplaces(`key_states`),
		k.KeyID, boolInt(k.Usable), k.ExpiresAt, k.BegunAt, k.WrittenAt, k.Cursor)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return s.markThrownAway(ctx, q, k.WrittenAt, k.KeyID,
			`SELECT 1 FROM key_states ks WHERE ks.key_id=? AND (ks.cursor=0) != (?=0)`, k.KeyID, k.Cursor)
	}
	return nil
}

// takeKeyTx stores what this request's own lookup said about the key that pays, by the rule that no older answer
// replaces a newer one, and refuses when the key may not be used by what is stored then. When the feed has been
// followed past the answer, an event in between may have been about this key and named nobody, because the order was
// not there yet: the key stays marked, and the next pass reads it again.
func (s *SQLiteStore) takeKeyTx(ctx context.Context, tx *sql.Tx, k KeyState, now int64) error {
	if k.KeyID == "" {
		return nil
	}
	k.WrittenAt = now
	if err := s.storeKeyState(ctx, tx, k); err != nil {
		return err
	}
	s.queries.Add(1)
	var stored KeyState
	if err := tx.QueryRowContext(ctx, `SELECT usable, expires_at FROM key_states WHERE key_id=?`, k.KeyID).
		Scan(&stored.Usable, &stored.ExpiresAt); err != nil {
		return err
	}
	if stored.unusableAt(now) {
		return ErrKeyUnusable
	}
	if IsWalletKeyID(k.KeyID) {
		// Another may have been heard to sign in with the wallet since, when nothing was ordered yet that is marked by it.
		s.queries.Add(1)
		var still bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM last_keys WHERE address=? AND key_id=?)`,
			walletRow(walletOf(k.KeyID)), k.KeyID).Scan(&still); err != nil {
			return err
		}
		if !still {
			return ErrKeyUnusable
		}
	}
	s.queries.Add(1)
	_, err := tx.ExecContext(ctx, `UPDATE key_states SET marked_at=max(marked_at, ?) WHERE key_id=? AND
		cursor < (SELECT CAST(cursor AS INTEGER) FROM feed_state WHERE id=1)`, now, k.KeyID)
	return err
}

func (s *SQLiteStore) StoredKeyState(ctx context.Context, keyID string) (KeyState, bool, error) {
	rows, err := s.query(ctx, `SELECT usable, expires_at, refreshed_at, written_at, cursor, marked_at
		FROM key_states WHERE key_id=?`, keyID)
	if err != nil {
		return KeyState{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return KeyState{}, false, rows.Err()
	}
	var k KeyState
	var usable int64
	if err := rows.Scan(&usable, &k.ExpiresAt, &k.BegunAt, &k.WrittenAt, &k.Cursor, &k.MarkedAt); err != nil {
		return KeyState{}, false, err
	}
	k.KeyID, k.Usable = keyID, usable != 0
	return k, true, rows.Err()
}

// KeyUnusable reads the stored state: from its end on a stored key counts as unusable, without anybody being asked.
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
	deleted, err := s.deletePlacingForwardTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if deleted > 0 {
		s.checkpointWAL(ctx)
	}
	return nil
}

func (s *SQLiteStore) CloseOrderWithDelete(ctx context.Context, orderID, providerAppID, sandboxID string, payload []byte, now int64) (int64, int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	var current string
	err = tx.QueryRowContext(ctx, `SELECT state FROM orders WHERE id=?`, orderID).Scan(&current)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, ErrNotFound
		}
		return 0, 0, err
	}
	if !StateMovesForward(OrderState(current), OrderClosed) {
		return 0, 0, ErrBackwardState
	}
	rowID, attempts, err := s.enqueueDeleteTx(ctx, tx, orderID, providerAppID, sandboxID, payload, now)
	if err != nil {
		return 0, 0, err
	}
	s.queries.Add(1)
	if _, err := tx.ExecContext(ctx, `UPDATE orders SET state=?, updated_at=?, closed_at=? WHERE id=? AND state=?`,
		string(OrderClosed), now, now, orderID, current); err != nil {
		return 0, 0, wrapUnique(err)
	}
	deleted, derr := s.deletePlacingForwardTx(ctx, tx, orderID)
	if derr != nil {
		return 0, 0, derr
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	if deleted > 0 {
		s.checkpointWAL(ctx)
	}
	return rowID, attempts, nil
}

func (s *SQLiteStore) SavePlacingForward(ctx context.Context, orderID, providerAppID string, forwardBody, payload []byte, sentAt int64) error {
	_, err := s.exec(ctx, `INSERT INTO placing_forwards(order_id,provider_app_id,forward_body,payload,updated_at)
		VALUES (?,?,?,?,?)
		ON CONFLICT(order_id) DO UPDATE SET provider_app_id=excluded.provider_app_id,
		forward_body=excluded.forward_body, payload=excluded.payload, updated_at=excluded.updated_at`,
		orderID, providerAppID, forwardBody, payload, sentAt)
	return err
}

func (s *SQLiteStore) ClaimOrderWork(ctx context.Context, orderID string, heldUntil int64, now int64) (bool, error) {
	s.queries.Add(1)
	res, err := s.db.ExecContext(ctx, `INSERT INTO order_work_claims(order_id,held_until) VALUES (?,?)
		ON CONFLICT(order_id) DO UPDATE SET held_until=excluded.held_until WHERE order_work_claims.held_until <= ?`,
		orderID, heldUntil, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *SQLiteStore) ReleaseOrderWork(ctx context.Context, orderID string) error {
	_, err := s.exec(ctx, `DELETE FROM order_work_claims WHERE order_id=?`, orderID)
	return err
}

func (s *SQLiteStore) EnqueueProviderDelete(ctx context.Context, orderID, providerAppID, sandboxID string, payload []byte, now int64) error {
	s.queries.Add(1)
	_, err := s.exec(ctx, `INSERT INTO provider_deletes
		(order_id,provider_app_id,sandbox_id,payload,attempts,created_at,next_try_at)
		SELECT ?,?,?,?,?,?,? WHERE NOT EXISTS
		(SELECT 1 FROM provider_deletes WHERE order_id=? AND sandbox_id=?)
		AND NOT EXISTS
		(SELECT 1 FROM orders WHERE provider_app_id=? AND sandbox_id=? AND sandbox_id != '' AND state=? AND id!=?)`,
		orderID, providerAppID, sandboxID, payload, int64(0), now, now,
		orderID, sandboxID, providerAppID, sandboxID, string(OrderOpen), orderID)
	return wrapUnique(err)
}

func (s *SQLiteStore) OpenOrderHoldingSandbox(ctx context.Context, providerAppID, sandboxID, exceptOrderID string) (string, error) {
	rows, err := s.query(ctx, `SELECT id FROM orders WHERE provider_app_id=? AND sandbox_id=? AND sandbox_id != '' AND state=? AND id!=? LIMIT 1`,
		providerAppID, sandboxID, string(OrderOpen), exceptOrderID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", rows.Err()
	}
	var id string
	if err := rows.Scan(&id); err != nil {
		return "", err
	}
	return id, nil
}

func (s *SQLiteStore) ProviderDeletesQueuedForOrder(ctx context.Context, orderID string) (int64, error) {
	rows, err := s.query(ctx, `SELECT COUNT(*) FROM provider_deletes WHERE order_id=?`, orderID)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	if !rows.Next() {
		return 0, rows.Err()
	}
	var n int64
	if err := rows.Scan(&n); err != nil {
		return 0, err
	}
	return n, rows.Err()
}

func (s *SQLiteStore) DueProviderDeletes(ctx context.Context, now int64) ([]ProviderDelete, error) {
	rows, err := s.query(ctx, `SELECT id,order_id,provider_app_id,sandbox_id,attempts,created_at,next_try_at,done
		FROM provider_deletes WHERE done=0 AND alerted=0 AND next_try_at<=? ORDER BY next_try_at`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProviderDelete{}
	for rows.Next() {
		var pd ProviderDelete
		var done int64
		if err := rows.Scan(&pd.ID, &pd.OrderID, &pd.ProviderAppID, &pd.SandboxID, &pd.Attempts, &pd.CreatedAt, &pd.NextTryAt, &done); err != nil {
			return nil, err
		}
		pd.Done = done != 0
		out = append(out, pd)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) SaveProviderDeleteAttempt(ctx context.Context, id, attempts, nextTryAt int64) error {
	_, err := s.exec(ctx, `UPDATE provider_deletes SET attempts=?, next_try_at=? WHERE id=?`, attempts, nextTryAt, id)
	return err
}

// FinishProviderDelete ends a delete that the provider took on with its answer
// at answeredAt, or one that is not to be sent any more, with 0.
func (s *SQLiteStore) FinishProviderDelete(ctx context.Context, id, answeredAt int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s.queries.Add(2)
	if _, err := tx.ExecContext(ctx, `UPDATE provider_deletes SET done=1, attempts=attempts+1 WHERE id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE orders SET stop_confirmed_at=?1 WHERE ?1>0 AND state=?2 AND stop_confirmed_at=0
		AND id=(SELECT order_id FROM provider_deletes WHERE id=?3)`, answeredAt, string(OrderClosed), id); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) NotifyProviderDeleteAlerted(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `UPDATE provider_deletes SET alerted=1 WHERE id=?`, id)
	return err
}

func (s *SQLiteStore) ProviderDeletePayload(ctx context.Context, id int64) ([]byte, error) {
	rows, err := s.query(ctx, `SELECT payload FROM provider_deletes WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, ErrNotFound
	}
	var payload []byte
	if err := rows.Scan(&payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func (s *SQLiteStore) ListPlacingForwards(ctx context.Context) ([]PlacingForward, error) {
	rows, err := s.query(ctx, `SELECT f.order_id, f.provider_app_id, f.forward_body, f.payload, f.updated_at
		FROM placing_forwards f JOIN orders o ON o.id = f.order_id
		WHERE o.state = ? ORDER BY f.updated_at`, string(OrderPlacing))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlacingForward
	for rows.Next() {
		var pf PlacingForward
		if err := rows.Scan(&pf.OrderID, &pf.ProviderAppID, &pf.ForwardBody, &pf.Payload, &pf.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, pf)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeletePlacingForward(ctx context.Context, orderID string) error {
	_, err := s.exec(ctx, `DELETE FROM placing_forwards WHERE order_id=?`, orderID)
	return err
}

func (s *SQLiteStore) StuckPlacingOrders(ctx context.Context, olderThan, now int64, limit int) ([]Order, error) {
	rows, err := s.query(ctx, `SELECT `+orderCols+` FROM orders o
		WHERE o.state=? AND o.created_at < ?
		AND NOT EXISTS (SELECT 1 FROM placing_forwards f WHERE f.order_id=o.id)
		AND NOT EXISTS (SELECT 1 FROM order_work_claims c WHERE c.order_id=o.id AND c.held_until > ?)
		ORDER BY o.created_at LIMIT ?`,
		string(OrderPlacing), olderThan, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Order{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) ProviderHasOpenOrders(ctx context.Context, providerAppID string) (bool, error) {
	rows, err := s.query(ctx, `SELECT 1 FROM orders WHERE provider_app_id=? AND state=? LIMIT 1`, providerAppID, string(OrderOpen))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

type windowRow struct {
	AccountID         string
	PrincipalID       string
	KeyID             string
	Micros            int64
	SandboxID         string
	WindowStart       int64
	ItemJSON          []byte
	AnswerJSON        []byte
	AccountItems      []byte
	CloseOrderID      string
	CloseAt           int64
	ItemClosed        bool
	StopOrderID       string
	RunSecs           int64
	AnsweredStop      bool
	CappedRunSecs     bool
	AlertStopCap      bool
	StopCapped        bool
	StopReasonOrderID string
	StopReason        string
	ReceivedAt        int64
}

func (s *SQLiteStore) UsageSnapshot(ctx context.Context, providerAppID string, windowStart int64, orderIDs, sandboxIDs []string) (*snapshot, error) {
	s.queries.Add(1)
	// One value each, however long the report: a statement takes 32766 at most.
	orders, err := json.Marshal(orderIDs)
	if err != nil {
		return nil, err
	}
	sandboxes, err := json.Marshal(sandboxIDs)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT 1 AS tag, id,provider_app_id,sandbox_id,account_id,principal_id,key_id,cpu,mem_gb,disk_gb,cpu_ksec_micros,mem_gb_ksec_micros,disk_gb_kmin_micros,state,created_at,updated_at,opened_at,closed_at,stop_confirmed_at,started_at,stop_asked_at,stop_reason
	FROM orders WHERE provider_app_id=?1 AND id IN (SELECT value FROM json_each(?3))
UNION ALL SELECT 2, sandbox_id, window_start, item_json, NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL, 0
	FROM usage_windows WHERE provider_app_id=?1 AND window_start=?2
UNION ALL SELECT 3, tv.account_id, tv.principal_id, tv.key_id, tv.serve, tv.reason, tv.refreshed_at, tv.payer_id, tv.scopes, NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL, 0
	FROM triple_verdicts tv WHERE (tv.account_id, tv.principal_id, tv.key_id) IN
		(SELECT account_id, principal_id, key_id FROM orders WHERE provider_app_id=?1 AND id IN (SELECT value FROM json_each(?3)))
UNION ALL SELECT 4, app_id, first_listed_at, NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL, 0
	FROM listings WHERE app_id=?1
UNION ALL SELECT 5, key_id, usable, expires_at, marked_at, written_at, NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL, 0
	FROM key_states WHERE key_id IN (SELECT key_id FROM orders WHERE provider_app_id=?1 AND id IN (SELECT value FROM json_each(?3)))
UNION ALL SELECT 6, sandbox_id, 1, NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL, 0
	FROM usage_windows WHERE provider_app_id=?1 AND sandbox_id IN (SELECT value FROM json_each(?4)) AND item_closed=1
UNION ALL SELECT 7, order_id, counts_from, ended_at, NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL, 0
	FROM order_stops WHERE order_id IN (SELECT value FROM json_each(?3)) AND ended_at>?2 AND counts_from<?2+60`,
		providerAppID, windowStart, string(orders), string(sandboxes))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snap := &snapshot{orders: map[string]*Order{}, windows: map[string]StoredWindow{}, triples: map[[3]string]storedTriple{},
		keys: map[string]storedKey{}, closedAccepted: map[string]bool{}, stops: map[string][]timeSpan{}}
	for rows.Next() {
		var tag int64
		var pad [21]any
		var cols [22]any
		cols[0] = &tag
		for i := 1; i < 22; i++ {
			cols[i] = &pad[i-1]
		}
		if err := rows.Scan(cols[:]...); err != nil {
			return nil, err
		}
		switch tag {
		case 1:
			o := &Order{}
			o.ID = anyToString(pad[0])
			o.ProviderAppID = anyToString(pad[1])
			o.SandboxID = anyToString(pad[2])
			o.AccountID = anyToString(pad[3])
			o.PrincipalID = anyToString(pad[4])
			o.KeyID = anyToString(pad[5])
			o.CPU = anyToInt(pad[6])
			o.MemGB = anyToInt(pad[7])
			o.DiskGB = anyToInt(pad[8])
			o.Rate.CPUKSecMicros = anyToInt(pad[9])
			o.Rate.MemGBKSecMicros = anyToInt(pad[10])
			o.Rate.DiskGBKMinMicros = anyToInt(pad[11])
			o.State = OrderState(anyToString(pad[12]))
			o.CreatedAt = anyToInt(pad[13])
			o.UpdatedAt = anyToInt(pad[14])
			o.OpenedAt = anyToInt(pad[15])
			o.ClosedAt = anyToInt(pad[16])
			o.StopConfirmedAt = anyToInt(pad[17])
			o.StartedAt = anyToInt(pad[18])
			o.StopAskedAt = anyToInt(pad[19])
			o.StopReason = anyToString(pad[20])
			snap.orders[o.ID] = o
		case 2:
			w := StoredWindow{SandboxID: anyToString(pad[0]), WindowStart: anyToInt(pad[1])}
			w.ItemJSON = []byte(anyToString(pad[2]))
			snap.windows[w.SandboxID] = w
		case 3:
			key := [3]string{anyToString(pad[0]), anyToString(pad[1]), anyToString(pad[2])}
			t := storedTriple{
				serve:       anyToInt(pad[3]) != 0,
				reason:      anyToString(pad[4]),
				refreshedAt: anyToInt(pad[5]),
				payerID:     anyToString(pad[6]),
			}
			if err := json.Unmarshal([]byte(anyToString(pad[7])), &t.scopes); err != nil {
				return nil, err
			}
			snap.triples[key] = t
		case 4:
			first := anyToInt(pad[1])
			snap.firstListedAt = &first
		case 5:
			snap.keys[anyToString(pad[0])] = storedKey{usable: anyToInt(pad[1]) != 0, expiresAt: anyToInt(pad[2]), markedAt: anyToInt(pad[3]), readAt: anyToInt(pad[4])}
		case 6:
			snap.closedAccepted[anyToString(pad[0])] = true
		case 7:
			id := anyToString(pad[0])
			snap.stops[id] = append(snap.stops[id], timeSpan{from: anyToInt(pad[1]), to: anyToInt(pad[2])})
		}
	}
	return snap, rows.Err()
}

func anyToString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	case nil:
		return ""
	default:
		return ""
	}
}

func anyToInt(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case int:
		return int64(t)
	case []byte:
		n := int64(0)
		for _, d := range string(t) {
			if d >= '0' && d <= '9' {
				n = n*10 + int64(d-'0')
			}
		}
		return n
	case nil:
		return 0
	default:
		return 0
	}
}

const stopRunCap = 5

// stopsKeptSecs is longer than a report may be late.
const stopsKeptSecs = 7 * 3600

func (s *SQLiteStore) InsertUsageWindowsBatch(ctx context.Context, providerAppID string, rowsIn []windowRow) ([]windowRow, error) {
	if len(rowsIn) == 0 {
		return rowsIn, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, r := range rowsIn {
		if r.CloseOrderID == "" {
			continue
		}
		s.queries.Add(1)
		if _, err := tx.ExecContext(ctx, `UPDATE orders SET state=?, closed_at=?, updated_at=? WHERE id=? AND state=?`,
			string(OrderClosed), r.CloseAt, r.CloseAt, r.CloseOrderID, string(OrderOpen)); err != nil {
			return nil, err
		}
	}
	for _, r := range rowsIn {
		if r.StopReasonOrderID == "" || r.StopReason == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE orders SET stop_reason=? WHERE id=? AND stop_reason<>?`,
			r.StopReason, r.StopReasonOrderID, r.StopReason); err != nil {
			return nil, err
		}
	}
	if err := s.capStopRunWindows(ctx, tx, providerAppID, rowsIn); err != nil {
		return nil, err
	}
	for part := range slices.Chunk(rowsIn, 1000) {
		if err := s.insertWindowsTx(ctx, tx, providerAppID, part); err != nil {
			return nil, err
		}
	}
	if err := s.addSpendOfReport(ctx, tx, providerAppID, rowsIn); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rowsIn, nil
}

// insertWindowsTx writes some of a report's minutes and what the account is told
// of them: a statement takes 32766 values at most, and the more the slower.
func (s *SQLiteStore) insertWindowsTx(ctx context.Context, tx *sql.Tx, providerAppID string, rows []windowRow) error {
	values := make([]string, 0, len(rows))
	args := make([]any, 0, len(rows)*11)
	oValues := make([]string, 0, len(rows))
	oArgs := make([]any, 0, len(rows)*5)
	for _, r := range rows {
		values = append(values, "(?,?,?,?,?,?,?,?,?,?,?)")
		args = append(args, providerAppID, r.SandboxID, r.WindowStart, r.ItemJSON, r.AnswerJSON, r.AccountItems,
			boolInt(r.AnsweredStop), r.RunSecs, boolInt(r.StopCapped), boolInt(r.ItemClosed), r.ReceivedAt)
		if len(r.AccountItems) == 0 || string(r.AccountItems) == "[]" || string(r.AccountItems) == "null" {
			continue
		}
		oValues = append(oValues, "(?,?,?,?,?,?,?,?,?)")
		oArgs = append(oArgs, providerAppID, r.SandboxID, r.WindowStart, r.AccountID, r.PrincipalID, r.KeyID, r.Micros, r.AccountItems, r.ReceivedAt)
	}
	s.queries.Add(1)
	if _, err := tx.ExecContext(ctx, `INSERT INTO usage_windows
		(provider_app_id,sandbox_id,window_start,item_json,answer_json,account_items,answered_stop,run_secs,stop_capped,item_closed,received_at)
		VALUES `+strings.Join(values, ","), args...); err != nil {
		return wrapUnique(err)
	}
	if len(oValues) == 0 {
		return nil
	}
	s.queries.Add(1)
	_, err := tx.ExecContext(ctx, `INSERT INTO account_outbox (provider_app_id,sandbox_id,window_start,account_id,principal_id,key_id,micros,items_json,created_at)
		VALUES `+strings.Join(oValues, ","), oArgs...)
	return wrapUnique(err)
}

func (s *SQLiteStore) addSpendOfReport(ctx context.Context, tx *sql.Tx, providerAppID string, rows []windowRow) error {
	spend := map[[2]string]int64{}
	for _, r := range rows {
		if len(r.AccountItems) == 0 || string(r.AccountItems) == "[]" || string(r.AccountItems) == "null" {
			continue
		}
		var items []AccountItem
		if err := json.Unmarshal(r.AccountItems, &items); err != nil {
			return err
		}
		if len(items) == 0 {
			continue
		}
		day := time.Unix(r.WindowStart, 0).UTC().Format("2006-01-02")
		account := r.AccountID
		if account == "" {
			account = items[0].AccountID
		}
		for _, it := range items {
			spend[[2]string{account, day}] += it.AmountMicros
		}
	}
	return s.upsertSpendTx(tx, spend)
}

func sortedSpendKeys(m map[[2]string]int64) [][2]string {
	keys := make([][2]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	return keys
}

// toldToStop is what came after a provider was told to stop a sandbox. Its next
// start and an answer "continue" wipe the slate.
type toldToStop struct {
	at      int64 // when it was told, 0 when it was not
	runs    int64 // minutes with run seconds that began after that
	alerted bool
}

func (s *SQLiteStore) sinceToldToStop(ctx context.Context, tx *sql.Tx, providerAppID, sandboxID, orderID string) (told toldToStop, err error) {
	s.queries.Add(1)
	err = tx.QueryRowContext(ctx, `WITH told AS (
		SELECT w.window_start, w.received_at, w.stop_capped FROM usage_windows w
		WHERE w.provider_app_id=?1 AND w.sandbox_id=?2 AND w.answered_stop=1 AND w.run_secs>0
		AND w.received_at>=(SELECT started_at FROM orders WHERE id=?3)
		AND w.window_start>COALESCE((SELECT MAX(c.window_start) FROM usage_windows c
			WHERE c.provider_app_id=?1 AND c.sandbox_id=?2 AND c.answered_stop=0), -1))
		SELECT COALESCE(MIN(received_at),0), COALESCE(MAX(stop_capped),0),
			(SELECT COUNT(*) FROM told WHERE window_start>=(SELECT MIN(received_at) FROM told)) FROM told`,
		providerAppID, sandboxID, orderID).Scan(&told.at, &told.alerted, &told.runs)
	return told, err
}

func (s *SQLiteStore) capStopRunWindows(ctx context.Context, tx *sql.Tx, providerAppID string, rowsIn []windowRow) error {
	for i := range rowsIn {
		r := &rowsIn[i]
		if r.StopOrderID == "" || !r.AnsweredStop || r.RunSecs <= 0 {
			continue
		}
		told, err := s.sinceToldToStop(ctx, tx, providerAppID, r.SandboxID, r.StopOrderID)
		if err != nil {
			return err
		}
		if told.runs < stopRunCap || r.WindowStart < told.at {
			continue
		}
		r.StopCapped, r.AlertStopCap = true, !told.alerted
		var items []AccountItem
		if len(r.AccountItems) > 0 {
			if err := json.Unmarshal(r.AccountItems, &items); err != nil {
				return err
			}
		}
		kept := items[:0]
		var micros int64
		for _, it := range items {
			if it.SKU == skuCPU || it.SKU == skuMem {
				continue
			}
			micros += it.AmountMicros
			kept = append(kept, it)
		}
		keptJSON, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		r.AccountItems = keptJSON
		r.Micros = micros
	}
	return nil
}

const payerOrdersClause = `o.state IN (?, ?) AND (
	EXISTS (SELECT 1 FROM triple_verdicts t
		WHERE t.account_id=o.account_id AND t.principal_id=o.principal_id AND t.key_id=o.key_id AND t.payer_id=?)
	OR (o.account_id=?
		AND NOT EXISTS (SELECT 1 FROM triple_verdicts t
			WHERE t.account_id=o.account_id AND t.principal_id=o.principal_id AND t.key_id=o.key_id AND t.payer_id!='')))`

const payerOrdersQuery = `SELECT ` + orderCols + ` FROM orders o WHERE ` + payerOrdersClause + ` ORDER BY created_at`

const payerWindowsQuery = `SELECT o.provider_app_id, o.sandbox_id, w.window_start, w.run_secs,
		EXISTS (SELECT 1 FROM usage_windows r WHERE r.provider_app_id = o.provider_app_id AND r.sandbox_id = o.sandbox_id AND r.run_secs > 0
			AND r.window_start > MAX(o.started_at, o.created_at) - 60 AND r.window_start <= MAX(o.started_at, o.created_at) + ?)
		FROM orders o JOIN usage_windows w
		ON w.provider_app_id = o.provider_app_id AND w.sandbox_id = o.sandbox_id
		WHERE ` + payerOrdersClause + `
		AND w.window_start = (SELECT MAX(x.window_start) FROM usage_windows x
			WHERE x.provider_app_id = o.provider_app_id AND x.sandbox_id = o.sandbox_id)`

func (s *SQLiteStore) ListOrdersOfPayer(ctx context.Context, payerID string) ([]Order, error) {
	rows, err := s.query(ctx, payerOrdersQuery,
		string(OrderPlacing), string(OrderOpen), payerID, payerID)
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

func (s *SQLiteStore) NewestOrderWindowsOfPayer(ctx context.Context, payerID string) (map[OrderWindowKey]OrderWindow, error) {
	rows, err := s.query(ctx, payerWindowsQuery,
		comingUpSecs, string(OrderPlacing), string(OrderOpen), payerID, payerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[OrderWindowKey]OrderWindow{}
	for rows.Next() {
		var w OrderWindow
		if err := rows.Scan(&w.ProviderAppID, &w.SandboxID, &w.WindowStart, &w.RunSecs, &w.RanSince); err != nil {
			return nil, err
		}
		out[OrderWindowKey{ProviderAppID: w.ProviderAppID, SandboxID: w.SandboxID}] = w
	}
	return out, rows.Err()
}
