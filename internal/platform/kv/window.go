package kv

import (
	"context"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// window keeps one sorted-set entry per request, scored by time: entries
// older than the window are dropped, and a request is refused when the
// window is full (it is then not recorded).
var window = redis.NewScript(`
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', tonumber(ARGV[1]) - tonumber(ARGV[2]))
if redis.call('ZCARD', KEYS[1]) >= tonumber(ARGV[3]) then
	return 0
end
redis.call('ZADD', KEYS[1], ARGV[1], ARGV[4])
redis.call('PEXPIRE', KEYS[1], ARGV[2])
return 1`)

var seq atomic.Uint64

// Window allows at most limit requests in any sliding window of the given
// length (ACCESS-04: exact, not a fixed bucket that resets).
func (s *Store) Window(ctx context.Context, key string, limit int, length time.Duration) (bool, error) {
	now := s.now()
	member := strconv.FormatInt(now.UnixNano(), 36) + "." + strconv.FormatUint(seq.Add(1), 36)
	n, err := window.Run(ctx, s.rdb, []string{key}, now.UnixMilli(), length.Milliseconds(), limit, member).Int()
	return n == 1, err
}

// TTL is the time left on a key, or 0 when it has none or does not exist.
func (s *Store) TTL(ctx context.Context, key string) (time.Duration, error) {
	d, err := s.rdb.PTTL(ctx, key).Result()
	if err != nil || d < 0 {
		return 0, err
	}
	return d, nil
}

// Strikes increments a counter that expires after ttl of quiet.
func (s *Store) Strikes(ctx context.Context, key string, ttl time.Duration) (int64, error) {
	pipe := s.rdb.TxPipeline()
	incr := pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, ttl)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	return incr.Val(), nil
}
