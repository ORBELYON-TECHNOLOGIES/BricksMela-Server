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
