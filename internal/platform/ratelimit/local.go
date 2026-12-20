// Package ratelimit holds an in-process limiter for cheap, read-only,
// high-frequency endpoints (location suggestions on every keystroke), where a
// Redis round trip would cost more than the work it guards. Each API instance
// counts on its own, so with N instances a client gets at most N times the
// limit; abuse of anything costly is limited in Redis (exact across
// instances) and at the Cloudflare edge.
package ratelimit

import (
	"sync"
	"time"
)

// maxKeys bounds memory in a flood of distinct keys; beyond it new keys are
// refused until the window turns (fail closed).
const maxKeys = 200_000

// Local is a fixed-window counter per key.
type Local struct {
	mu     sync.Mutex
	window time.Duration
	start  time.Time
	counts map[string]int
	now    func() time.Time
}

// NewLocal makes a limiter with windows of the given length.
func NewLocal(window time.Duration, now func() time.Time) *Local {
	return &Local{window: window, counts: map[string]int{}, now: now}
}

// Allow counts one event for key; false (with the wait) when the key has
// used its limit in the current window.
func (l *Local) Allow(key string, limit int) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.start) >= l.window || now.Before(l.start) {
		l.start = now.Truncate(l.window)
		clear(l.counts)
	}
	wait := l.start.Add(l.window).Sub(now)
	n, seen := l.counts[key]
	if !seen && len(l.counts) >= maxKeys {
		return false, wait
	}
	if n >= limit {
		return false, wait
	}
	l.counts[key] = n + 1
	return true, 0
}
