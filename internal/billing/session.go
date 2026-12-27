package billing

import (
	"context"
	"fmt"
	"strconv"

	"github.com/redis/go-redis/v9"
)

const sessionKeyPrefix = "billing:compute:"

// Session holds the billing state for a running sandbox.
type Session struct {
	SandboxID     string
	Owner         string
	Provider      string
	NextVoucherAt int64  // unix timestamp when the next period should be pre-charged
	PricePerSec   string // neuron/sec as decimal; empty = use flat rate fallback
}

func sessionKey(sandboxID string) string {
	return sessionKeyPrefix + sandboxID
}

func CreateSession(ctx context.Context, rdb *redis.Client, s Session) error {
	key := sessionKey(s.SandboxID)
	return rdb.HSet(ctx, key,
		"sandbox_id", s.SandboxID,
		"owner", s.Owner,
		"provider", s.Provider,
		"next_voucher_at", s.NextVoucherAt,
		"price_per_sec", s.PricePerSec,
	).Err()
}

func GetSession(ctx context.Context, rdb *redis.Client, sandboxID string) (*Session, error) {
	vals, err := rdb.HGetAll(ctx, sessionKey(sandboxID)).Result()
	if err != nil {
		return nil, err
	}
	if len(vals) == 0 {
		return nil, nil
	}
	return sessionFromMap(vals)
}

var skipUntilScript = redis.NewScript(`
local at = redis.call('HGET', KEYS[1], 'next_voucher_at')
if at and tonumber(at) < tonumber(ARGV[1]) then
  redis.call('HSET', KEYS[1], 'next_voucher_at', ARGV[1])
end
return 0`)

// SkipUntil lets a session owe nothing for the time before t. It never moves
// the next charge back, so what is paid is not charged twice, and it leaves a
// session that was closed meanwhile closed.
func SkipUntil(ctx context.Context, rdb *redis.Client, sandboxID string, t int64) error {
	return skipUntilScript.Run(ctx, rdb, []string{sessionKey(sandboxID)}, t).Err()
}

var moveClockScript = redis.NewScript(`
local at = redis.call('HGET', KEYS[1], 'next_voucher_at')
if at and tonumber(at) == tonumber(ARGV[1]) then
  redis.call('HSET', KEYS[1], 'next_voucher_at', ARGV[2])
  return 1
end
return 0`)

// MoveClock moves the next charge of a session from one time to another, unless
// somebody else has moved it or closed the session meanwhile. It tells whether
// it did.
func MoveClock(ctx context.Context, rdb *redis.Client, sandboxID string, from, to int64) (bool, error) {
	n, err := moveClockScript.Run(ctx, rdb, []string{sessionKey(sandboxID)}, from, to).Int()
	return n == 1, err
}

func DeleteSession(ctx context.Context, rdb *redis.Client, sandboxID string) error {
	return rdb.Del(ctx, sessionKey(sandboxID)).Err()
}

// ScanAllSessions returns all active billing sessions.
func ScanAllSessions(ctx context.Context, rdb *redis.Client) ([]Session, error) {
	var sessions []Session
	var cursor uint64
	for {
		keys, next, err := rdb.Scan(ctx, cursor, sessionKeyPrefix+"*", 100).Result()
		if err != nil {
			return nil, fmt.Errorf("scan sessions: %w", err)
		}
		for _, key := range keys {
			vals, err := rdb.HGetAll(ctx, key).Result()
			if err != nil || len(vals) == 0 {
				continue
			}
			s, err := sessionFromMap(vals)
			if err != nil {
				continue
			}
			sessions = append(sessions, *s)
		}
		if next == 0 {
			break
		}
		cursor = next
	}
	return sessions, nil
}

func sessionFromMap(m map[string]string) (*Session, error) {
	nextVoucherAt, _ := strconv.ParseInt(m["next_voucher_at"], 10, 64)
	return &Session{
		SandboxID:     m["sandbox_id"],
		Owner:         m["owner"],
		Provider:      m["provider"],
		NextVoucherAt: nextVoucherAt,
		PricePerSec:   m["price_per_sec"],
	}, nil
}
