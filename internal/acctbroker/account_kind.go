package acctbroker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const (
	AccountKindService = "account-service"
	AccountKindStandIn = "stand-in"
)

const accountKindTable = `CREATE TABLE IF NOT EXISTS account_kind (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	kind TEXT NOT NULL
)`

func (s *SQLiteStore) readAccountKind(ctx context.Context) (string, error) {
	kind := ""
	s.queries.Add(1)
	if err := s.db.QueryRowContext(ctx, `SELECT kind FROM account_kind WHERE id=1`).Scan(&kind); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	if kind != AccountKindService && kind != AccountKindStandIn {
		return "", fmt.Errorf("the database names the account kind %q, which the broker does not know", kind)
	}
	return kind, nil
}

func (s *SQLiteStore) SettleAccountKind(ctx context.Context, dbPath, kind string) error {
	if kind != AccountKindService && kind != AccountKindStandIn {
		return fmt.Errorf("the broker does not know the account kind %q", kind)
	}
	stored, err := s.readAccountKind(ctx)
	if err != nil {
		return err
	}
	if stored == "" {
		stored = kind
		var hasOrders bool
		s.queries.Add(1)
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM orders)`).Scan(&hasOrders); err != nil {
			return err
		}
		if hasOrders {
			stored = AccountKindStandIn
		}
	}
	if stored == kind {
		if _, err := s.exec(ctx, `INSERT OR IGNORE INTO account_kind (id, kind) VALUES (1, ?)`, kind); err != nil {
			return err
		}
		back, err := s.readAccountKind(ctx)
		if err != nil {
			return err
		}
		stored = back
	}
	if stored != kind {
		if kind == AccountKindStandIn {
			return fmt.Errorf("ACCOUNT_FAKE_FILE is set, but the database %s belongs to a real account service: the stand-in would settle its customers' charges. Point DB_PATH at a new file, or set ACCOUNT_URL.", dbPath)
		}
		return fmt.Errorf("ACCOUNT_URL is set, but the database %s was used with the stand-in (ACCOUNT_FAKE_FILE): its orders and charges name accounts that do not exist there. Point DB_PATH at a new file.", dbPath)
	}
	return nil
}
