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

// mayTellAccountUnreachable lets whoever is failing tell the operator of the
// unreachable account service at most once an hour: the feed's alert and the
// pass's alert of failing lookups share it, until one of them works again.
func (b *Broker) mayTellAccountUnreachable(now time.Time) bool {
	b.unreachableToldMu.Lock()
	defer b.unreachableToldMu.Unlock()
	if !b.unreachableToldAt.IsZero() && now.Sub(b.unreachableToldAt) < feedFailsAlertEvery {
		return false
	}
	b.unreachableToldAt = now
	return true
}

// noteAccountReachable forgets the shared stamp of the unreachable alerts: a
// new failure of another kind is told even within the hour of the last one.
func (b *Broker) noteAccountReachable() {
	b.unreachableToldMu.Lock()
	defer b.unreachableToldMu.Unlock()
	b.unreachableToldAt = time.Time{}
}

// stopFarFuture is what an order without any known stop gets: it names no
// order until a verdict or a mark of it is stored.
const stopFarFuture = 4102444800

// firstStopForTheAlert names the order that will be stopped first while the
// account service cannot be asked, from the verdicts and the marks of the keys
// that lookups fail for, whichever stop comes earlier.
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
		MIN(COALESCE(NULLIF(t.refreshed_at, 0), ?), COALESCE(NULLIF(ks.marked_at, 0), ?)) AS first
		FROM orders o
		LEFT JOIN triple_verdicts t ON t.account_id = o.account_id AND t.principal_id = o.principal_id AND t.key_id = o.key_id
		LEFT JOIN key_states ks ON ks.key_id = o.key_id
		WHERE o.state = ?
		GROUP BY o.id
		ORDER BY first
		LIMIT 1`, stopFarFuture, stopFarFuture, string(OrderOpen)).Scan(&orderID, &stopped)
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
