package acctusage

import (
	"context"
	"encoding/json"

	"github.com/redis/go-redis/v9"
)

func (l *Ledger) AddWindow(ctx context.Context, w Window) error {
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	mark, err := l.rdb.Get(ctx, handoverKeyPrefix+w.SandboxID).Int64()
	if err != nil && !Absent(err) {
		return err
	}
	if w.Start <= mark {
		return ErrWindowHandOver
	}
	member := redis.Z{Score: float64(w.Start), Member: windowMember(w.SandboxID, w.Start)}
	pipe := l.rdb.TxPipeline()
	pipe.Set(ctx, windowKey(w.SandboxID, w.Start), b, 0)
	pipe.ZAdd(ctx, windowIndexKey, member)
	pipe.ZAdd(ctx, windowQueueKey, member)
	_, err = pipe.Exec(ctx)
	return err
}
