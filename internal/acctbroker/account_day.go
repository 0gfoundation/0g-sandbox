package acctbroker

import (
	"context"
	"database/sql"
	"time"

	"go.uber.org/zap"
)

type firstStopOfOpenOrders interface {
	FirstStopOfOpenOrders(ctx context.Context, stale int64) (orderID string, firstStopAt int64, ok bool)
}

// feedMayTell gives the feed its alert once an hour, whatever a single key has been told about meanwhile.
func (b *Broker) feedMayTell(now time.Time) bool {
	b.unreachableToldMu.Lock()
	defer b.unreachableToldMu.Unlock()
	if !b.feedToldAt.IsZero() && now.Sub(b.feedToldAt) < feedFailsAlertEvery {
		return false
	}
	b.feedToldAt = now
	return true
}

// lookupsMayTell gives the failing lookups theirs once an hour, and leaves the word to a feed that fails as well: that
// one tells again before the five minutes on top of its hour are over.
func (b *Broker) lookupsMayTell(now time.Time) bool {
	b.unreachableToldMu.Lock()
	defer b.unreachableToldMu.Unlock()
	if !b.feedToldAt.IsZero() && now.Sub(b.feedToldAt) < feedFailsAlertEvery+feedFailsAlertAfter ||
		!b.lookupsToldAt.IsZero() && now.Sub(b.lookupsToldAt) < feedFailsAlertEvery {
		return false
	}
	b.lookupsToldAt = now
	return true
}

const stopFarFuture = 4102444800

func (b *Broker) firstStopForTheAlert(ctx context.Context) (map[string]any, bool) {
	st, ok := b.Store.(firstStopOfOpenOrders)
	if !ok {
		return nil, false
	}
	lookup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	orderID, firstStopAt, found := st.FirstStopOfOpenOrders(lookup, b.accountStaleSecs())
	if !found {
		return nil, false
	}
	return map[string]any{"first_order": orderID, "first_stop_at": firstStopAt}, true
}

func (s *SQLiteStore) FirstStopOfOpenOrders(ctx context.Context, stale int64) (string, int64, bool) {
	s.queries.Add(1)
	var orderID string
	var stopped int64
	err := s.db.QueryRowContext(ctx, `SELECT o.id,
		MIN(COALESCE(NULLIF(t.refreshed_at, 0), ?), COALESCE(NULLIF(
			CASE WHEN substr(o.key_id, 1, ?) = ? THEN ks.written_at ELSE ks.marked_at END, 0), ?)) AS first
		FROM orders o
		LEFT JOIN triple_verdicts t ON t.account_id = o.account_id AND t.principal_id = o.principal_id AND t.key_id = o.key_id
		LEFT JOIN key_states ks ON ks.key_id = o.key_id
		WHERE o.state = ? AND COALESCE(ks.usable, 1) AND COALESCE(t.serve, 1)
		GROUP BY o.id
		ORDER BY first
		LIMIT 1`, stopFarFuture, len(walletKeyPrefix), walletKeyPrefix, stopFarFuture, string(OrderOpen)).Scan(&orderID, &stopped)
	if err == sql.ErrNoRows {
		return "", 0, false
	}
	if err != nil {
		zap.L().Warn("the first stop of the unreachable alert could not be read", zap.Error(err))
		return "", 0, false
	}
	if stopped >= stopFarFuture {
		return "", 0, false
	}
	return orderID, stopped + stale, true
}
