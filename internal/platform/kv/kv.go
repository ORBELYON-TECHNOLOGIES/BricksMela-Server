// Package kv wraps Redis for short-lived data: rate limits (GCRA, AUTH-06),
// daily fair-use counters, the token deny-list and search snapshots. The
// code talks to Redis only through this package (section 19.4), so Valkey
// can replace Redis with a configuration change.
package kv

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/ist"
)

// Store is the connection to Redis and the operations the code uses on it.
type Store struct {
	rdb *redis.Client
	now func() time.Time

	// Whether Redis is short of memory, as last read, and when to read it
	// again (Unix nanoseconds). See SetCache.
	tight     atomic.Bool
	nextCheck atomic.Int64
	// memory returns Redis's own memory report (INFO memory).
	memory func(ctx context.Context) (string, error)
}

// Open connects to Redis from a redis:// URL.
func Open(ctx context.Context, url string) (*Store, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, errors.New("kv: invalid Redis URL")
	}
	Tune(opt)
	rdb := redis.NewClient(opt)
	rdb.AddHook(&breaker{})
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		return nil, fmt.Errorf("kv: ping: %w", err)
	}
	return &Store{rdb: rdb, now: time.Now}, nil
}

// New wraps an existing client (tests use an in-process Redis).
func New(rdb *redis.Client, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	rdb.AddHook(&breaker{})
	return &Store{rdb: rdb, now: now}
}

// Close closes the connections to Redis.
func (s *Store) Close() error { return s.rdb.Close() }

// Ping reports whether Redis answers.
func (s *Store) Ping(ctx context.Context) error { return s.rdb.Ping(ctx).Err() }

// gcra is the generic cell rate algorithm: at most `limit` events per period,
// spread evenly, with a burst of `limit`. Returns {allowed, retry_after_ms}.
var gcra = redis.NewScript(`
local now = tonumber(ARGV[1])
local interval = tonumber(ARGV[2])
local tolerance = tonumber(ARGV[3])
local tat = tonumber(redis.call('GET', KEYS[1]) or now)
if tat < now then tat = now end
local allow_at = tat + interval - tolerance
if allow_at > now then
  return {0, allow_at - now}
end
local new_tat = tat + interval
redis.call('SET', KEYS[1], new_tat, 'PX', math.ceil(new_tat - now))
return {1, 0}
`)

// Allow consumes one event from the bucket `key` allowing `limit` per
// `period`. When refused it returns how long to wait.
func (s *Store) Allow(ctx context.Context, key string, limit int, period time.Duration) (bool, time.Duration, error) {
	if limit <= 0 {
		return false, period, nil
	}
	interval := period.Milliseconds() / int64(limit)
	if interval < 1 {
		interval = 1
	}
	res, err := gcra.Run(ctx, s.rdb, []string{"rl:" + key},
		s.now().UnixMilli(), interval, period.Milliseconds()).Int64Slice()
	if err != nil {
		return false, 0, err
	}
	return res[0] == 1, time.Duration(res[1]) * time.Millisecond, nil
}

// daily increments a counter that resets at midnight IST.
var daily = redis.NewScript(`
local v = redis.call('INCRBY', KEYS[1], ARGV[1])
if v == tonumber(ARGV[1]) then redis.call('PEXPIREAT', KEYS[1], ARGV[2]) end
return v
`)

// Daily counts one use of `key` today (IST) and reports whether it is within
// limit. A refused use is not counted.
func (s *Store) Daily(ctx context.Context, key string, limit int) (used int, ok bool, err error) {
	now := s.now()
	k := "day:" + ist.DayKey(now) + ":" + key
	v, err := daily.Run(ctx, s.rdb, []string{k}, 1, ist.NextMidnight(now).UnixMilli()).Int()
	if err != nil {
		return 0, false, err
	}
	if v > limit {
		_ = s.rdb.Decr(ctx, k).Err()
		return limit, false, nil
	}
	return v, true, nil
}

// DailyCount reads today's count without changing it.
func (s *Store) DailyCount(ctx context.Context, key string) (int, error) {
	v, err := s.rdb.Get(ctx, "day:"+ist.DayKey(s.now())+":"+key).Int()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return v, err
}

// Failures counts failures in a sliding window and reports the count.
func (s *Store) Failures(ctx context.Context, key string, window time.Duration) (int, error) {
	pipe := s.rdb.TxPipeline()
	incr := pipe.Incr(ctx, "fail:"+key)
	pipe.ExpireNX(ctx, "fail:"+key, window)
	if _, err := pipe.Exec(ctx); err != nil {
		return 0, err
	}
	return int(incr.Val()), nil
}

// Guess counts one guess at a secret (a password, a code) before the guess
// is checked, and reports whether it may be checked. Counting first is what
// makes the limit hold: when the count was taken after the check, guesses
// sent at the same moment were all checked before any of them counted.
//
// n is this guess's number in the window. A caller locks the key when a
// wrong guess has n at the limit, clears the count after a right one, and
// calls Forgive for a guess it could not check. A guess beyond the limit is
// refused here, and the key is locked for the window.
func (s *Store) Guess(ctx context.Context, key string, limit int, window time.Duration) (n int, ok bool, err error) {
	n, err = s.Failures(ctx, key, window)
	if err != nil {
		return 0, false, err
	}
	if n > limit {
		// Not extended by each further guess: the lock ends one window
		// after it was first set.
		if err := s.rdb.SetNX(ctx, "lock:"+key, 1, window).Err(); err != nil {
			return n, false, err
		}
		return n, false, nil
	}
	return n, true, nil
}

// forgive takes one count back and never goes below zero: the counter may
// have been cleared or have expired since the count was made.
var forgive = redis.NewScript(`
local n = tonumber(redis.call('GET', KEYS[1]) or '0')
if n > 1 then
  redis.call('DECR', KEYS[1])
elseif n == 1 then
  redis.call('DEL', KEYS[1])
end
return 0
`)

// Forgive takes back the count of a guess that could not be checked (the
// server was busy, the request ended, the database did not answer): it says
// nothing about whether the guess was right.
func (s *Store) Forgive(ctx context.Context, key string) error {
	return forgive.Run(ctx, s.rdb, []string{"fail:" + key}).Err()
}

// ClearFailures resets a failure counter after a success.
func (s *Store) ClearFailures(ctx context.Context, key string) error {
	return s.rdb.Del(ctx, "fail:"+key).Err()
}

// Lock sets a lock flag for d (account lockout).
func (s *Store) Lock(ctx context.Context, key string, d time.Duration) error {
	return s.rdb.Set(ctx, "lock:"+key, 1, d).Err()
}

// Locked reports the time left on a lock, or 0.
func (s *Store) Locked(ctx context.Context, key string) (time.Duration, error) {
	d, err := s.rdb.PTTL(ctx, "lock:"+key).Result()
	if err != nil || d < 0 {
		return 0, err
	}
	return d, nil
}

// Deny adds a revoked session to the deny-list for the remaining life of its
// access tokens.
func (s *Store) Deny(ctx context.Context, sessionID string, ttl time.Duration) error {
	return s.rdb.Set(ctx, "deny:"+sessionID, 1, ttl).Err()
}

// Denied reports whether a session was revoked.
func (s *Store) Denied(ctx context.Context, sessionID string) (bool, error) {
	n, err := s.rdb.Exists(ctx, "deny:"+sessionID).Result()
	return n > 0, err
}

// Get returns a cached value, or ok=false.
func (s *Store) Get(ctx context.Context, key string) ([]byte, bool, error) {
	b, err := s.rdb.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	return b, err == nil, err
}

// Set stores a value for ttl.
func (s *Store) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	return s.rdb.Set(ctx, key, value, ttl).Err()
}

// Redis holds two kinds of keys under one memory limit, and it evicts
// nothing: the ones the service cannot work without (limits, lockouts,
// codes, idempotency keys) and caches, which only save work. Caches are
// written while Redis has room and skipped above cacheCeiling of its limit,
// so a flood of different searches fills the cache and stops there, instead
// of filling Redis until it turns away the writes that matter.
const (
	cacheCeiling     = 0.6
	memoryCheckEvery = 5 * time.Second
)

// SetCache stores a value that can be computed again. It is not stored, and
// no error is returned, while Redis is above cacheCeiling of its memory
// limit.
func (s *Store) SetCache(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if s.memoryTight(ctx) {
		return nil
	}
	return s.Set(ctx, key, value, ttl)
}

// memoryTight reads Redis's memory use at most every memoryCheckEvery. A
// Redis that does not answer, or that has no memory limit, is not tight:
// the write that follows fails or succeeds on its own.
func (s *Store) memoryTight(ctx context.Context) bool {
	now := time.Now().UnixNano()
	next := s.nextCheck.Load()
	if now < next || !s.nextCheck.CompareAndSwap(next, now+int64(memoryCheckEvery)) {
		return s.tight.Load()
	}
	read := s.memory
	if read == nil {
		read = func(ctx context.Context) (string, error) { return s.rdb.Info(ctx, "memory").Result() }
	}
	report, err := read(ctx)
	if err != nil {
		s.tight.Store(false)
		return false
	}
	used, limit := memoryField(report, "used_memory"), memoryField(report, "maxmemory")
	tight := limit > 0 && float64(used) > cacheCeiling*float64(limit)
	if tight && !s.tight.Load() {
		slog.Warn("redis memory above the cache ceiling: caches are not written", "used", used, "limit", limit)
	}
	s.tight.Store(tight)
	return tight
}

// memoryField reads one number of Redis's memory report ("name:value" lines).
func memoryField(report, name string) int64 {
	for line := range strings.SplitSeq(report, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), name+":"); ok {
			n, _ := strconv.ParseInt(v, 10, 64)
			return n
		}
	}
	return 0
}

// SetNX stores a value only if the key is new; reports whether it was stored.
func (s *Store) SetNX(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	res, err := s.rdb.SetArgs(ctx, key, value, redis.SetArgs{Mode: "NX", TTL: ttl}).Result()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	return res == "OK", err
}

// Del removes keys.
func (s *Store) Del(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	return s.rdb.Del(ctx, keys...).Err()
}

// Incr increments a version counter (search freshness, section 21.4).
func (s *Store) Incr(ctx context.Context, key string) (int64, error) {
	return s.rdb.Incr(ctx, key).Result()
}

// Versions reads several version counters in one round trip (0 when unset).
func (s *Store) Versions(ctx context.Context, keys ...string) ([]int64, error) {
	vals, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	out := make([]int64, len(keys))
	for i, v := range vals {
		if str, ok := v.(string); ok {
			n, err := strconv.ParseInt(str, 10, 64)
			if err != nil {
				return nil, err
			}
			out[i] = n
		}
	}
	return out, nil
}

// Publish sends a small invalidation message to every API instance.
func (s *Store) Publish(ctx context.Context, channel, message string) error {
	return s.rdb.Publish(ctx, channel, message).Err()
}

// Subscribe listens to a channel until ctx ends.
func (s *Store) Subscribe(ctx context.Context, channel string, fn func(string)) {
	sub := s.rdb.Subscribe(ctx, channel)
	defer sub.Close()
	ch := sub.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case m, ok := <-ch:
			if !ok {
				return
			}
			fn(m.Payload)
		}
	}
}

// Itoa is a small helper for building keys.
func Itoa(n int64) string { return strconv.FormatInt(n, 10) }

// ErrUnavailable marks a Redis outage (network or timeout, not a Redis
// reply). Callers that must not act without Redis (sign-in lockout, codes,
// Show number, Tag, payments) return it, which answers 503 with Retry-After;
// read paths treat it as "no cache, no counting" and carry on (IsDown).
var ErrUnavailable = apperr.Retry(apperr.Unavailable, 30*time.Second)

// IsDown reports a Redis outage.
func IsDown(err error) bool { return errors.Is(err, ErrUnavailable) }

// down tags a connection or timeout failure; Redis's own replies (such as
// NOSCRIPT, which script loading relies on) and "no such key" pass unchanged,
// except the replies with which Redis turns work away as a whole (refusing).
func down(err error) error {
	var reply redis.Error
	if err == nil || errors.Is(err, redis.Nil) || IsDown(err) {
		return err
	}
	if errors.As(err, &reply) && !refusing(reply.Error()) {
		return err
	}
	logOutage(err)
	return errors.Join(ErrUnavailable, err)
}

// refusing reports a reply that means Redis cannot serve for now: it is out
// of memory (it runs with a memory limit and evicts nothing), still loading
// its data after a start, unable to write to disk, or a read-only replica.
// For callers these are an outage like any other: without this they would
// answer every request that counts or caches with an internal error.
func refusing(reply string) bool {
	for _, prefix := range []string{"OOM ", "LOADING ", "MISCONF ", "READONLY "} {
		if strings.HasPrefix(reply, prefix) {
			return true
		}
	}
	return strings.Contains(reply, "OOM command not allowed")
}

// lastOutageLog is when an outage was last reported, in Unix milliseconds.
var lastOutageLog atomic.Int64

// logOutage reports an outage at most every 10 seconds, not once per request.
func logOutage(err error) {
	now := time.Now().UnixMilli()
	last := lastOutageLog.Load()
	if now-last >= 10_000 && lastOutageLog.CompareAndSwap(last, now) {
		slog.Warn("redis unavailable: degraded mode", "err", err)
	}
}

// Tune sets the client timeouts: Redis answers in about a millisecond, so a
// slow or absent Redis is given up on quickly and retried once.
func Tune(opt *redis.Options) {
	opt.DialTimeout = 500 * time.Millisecond
	opt.ReadTimeout = 500 * time.Millisecond
	opt.WriteTimeout = 500 * time.Millisecond
	opt.PoolTimeout = time.Second
	opt.MaxRetries = 1
}

// breakerOpen is how long Redis is skipped after it failed: requests get the
// outage answer at once instead of each waiting for a timeout, and Redis is
// tried again after it.
const breakerOpen = 2 * time.Second

// breaker tags outages (down) and, after one, skips Redis for breakerOpen.
type breaker struct{ openUntil atomic.Int64 }

func (b *breaker) skipping() bool { return time.Now().UnixNano() < b.openUntil.Load() }

// record tags an outage and opens the breaker. A command that failed
// because the caller's own context ended (the client went away, or the
// request ran out of time) says nothing about Redis and is passed on as it
// is: otherwise one abandoned request would switch Redis off for every
// other request of this process, which a client could do on purpose.
func (b *breaker) record(ctx context.Context, err error) error {
	if err == nil || (ctx.Err() != nil && !IsDown(err)) {
		return err
	}
	err = down(err)
	if IsDown(err) {
		b.openUntil.Store(time.Now().Add(breakerOpen).UnixNano())
	}
	return err
}

func (b *breaker) DialHook(next redis.DialHook) redis.DialHook { return next }

func (b *breaker) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if b.skipping() {
			cmd.SetErr(ErrUnavailable)
			return ErrUnavailable
		}
		err := b.record(ctx, next(ctx, cmd))
		if err != nil && !errors.Is(err, redis.Nil) {
			cmd.SetErr(err)
		}
		return err
	}
}

func (b *breaker) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if b.skipping() {
			for _, c := range cmds {
				c.SetErr(ErrUnavailable)
			}
			return ErrUnavailable
		}
		err := b.record(ctx, next(ctx, cmds))
		for _, c := range cmds {
			if e := b.record(ctx, c.Err()); e != nil && !errors.Is(e, redis.Nil) {
				c.SetErr(e)
			}
		}
		return err
	}
}
