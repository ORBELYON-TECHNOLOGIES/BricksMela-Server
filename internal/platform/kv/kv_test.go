package kv_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/internal/testsupport"
)

// A missing key is not an outage; Redis's own script handling still works
// through the outage hook (the first run of a script answers NOSCRIPT and
// is loaded); an unreachable Redis is tagged as an outage (503, Retry-After)
// and, after one failure, skipped at once instead of waiting each time.
func TestOutageTaggingAndBreaker(t *testing.T) {
	ctx := context.Background()
	now := func() time.Time { return time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC) }
	store, m := testsupport.Redis(t, now)

	if _, ok, err := store.Get(ctx, "missing"); ok || err != nil {
		t.Fatalf("missing key: ok %v, err %v", ok, err)
	}
	// Scripts (rate limit, daily counter) load on first use and run after.
	for i := range 3 {
		if ok, _, err := store.Allow(ctx, "probe", 2, time.Minute); err != nil || ok != (i < 2) {
			t.Fatalf("rate limit call %d: ok %v, err %v", i, ok, err)
		}
	}
	if _, ok, err := store.Daily(ctx, "probe", 1); err != nil || !ok {
		t.Fatalf("daily counter: ok %v, err %v", ok, err)
	}

	m.Close()
	_, _, err := store.Get(ctx, "any")
	if !kv.IsDown(err) {
		t.Fatalf("an unreachable Redis is not an outage: %v", err)
	}
	if e := apperr.As(err); e == nil || e.Code != apperr.Unavailable || e.RetryAfter <= 0 {
		t.Fatalf("outage error: %+v", e)
	}
	// The breaker answers at once while open.
	start := time.Now()
	for range 50 {
		if _, _, err := store.Allow(ctx, "probe", 2, time.Minute); !kv.IsDown(err) {
			t.Fatalf("while the breaker is open: %v", err)
		}
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("50 calls during an outage took %s; the breaker should answer at once", d)
	}
	if kv.IsDown(nil) || kv.IsDown(errors.New("other")) {
		t.Fatal("IsDown must be true for outages only")
	}
}

// TestAnEndedRequestIsNotAnOutage covers a command that fails because the
// caller's own context ended. Redis is healthy, so the error is passed on as
// it is and the next request is served.
//
// Before, such an error opened the breaker: one abandoned request made every
// other request of the process see Redis as down for two seconds.
func TestAnEndedRequestIsNotAnOutage(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC) }
	store, _ := testsupport.Redis(t, now)
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	late, done := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer done()
	for name, ctx := range map[string]context.Context{"cancelled": ended, "out of time": late} {
		if _, _, err := store.Allow(ctx, "probe", 5, time.Minute); err == nil || kv.IsDown(err) {
			t.Fatalf("%s request: %v, want its own context error and no outage", name, err)
		}
		if _, _, err := store.Get(ctx, "any"); err == nil || kv.IsDown(err) {
			t.Fatalf("%s request: %v, want its own context error and no outage", name, err)
		}
		if ok, _, err := store.Allow(context.Background(), "probe", 5, time.Minute); err != nil || !ok {
			t.Fatalf("the request after a %s one: ok %v, err %v", name, ok, err)
		}
	}
}

// TestRedisRefusingWorkIsAnOutage covers the replies with which Redis turns
// work away as a whole (out of memory, loading, cannot write to disk): they
// are an outage, answered 503 with Retry-After, not an internal error.
func TestRedisRefusingWorkIsAnOutage(t *testing.T) {
	now := func() time.Time { return time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC) }
	for _, reply := range []string{
		"OOM command not allowed when used memory > 'maxmemory'.",
		"LOADING Redis is loading the dataset in memory",
		"MISCONF Redis is configured to save RDB snapshots, but it's currently unable to persist to disk.",
	} {
		store, m := testsupport.Redis(t, now)
		m.SetError(reply)
		if _, _, err := store.Allow(context.Background(), "probe", 5, time.Minute); !kv.IsDown(err) {
			t.Fatalf("%q is not an outage: %v", reply, err)
		}
	}
	// Any other reply is the command's own error.
	store, m := testsupport.Redis(t, now)
	m.SetError("ERR unknown command")
	if _, _, err := store.Get(context.Background(), "any"); err == nil || kv.IsDown(err) {
		t.Fatalf("an ordinary error reply: %v", err)
	}
}
