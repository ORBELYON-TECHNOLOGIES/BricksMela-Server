// Package breaker stops calling an outside service that keeps failing.
//
// Without it, every request that needs the service waits for the full
// timeout while the service is down, and the waiting requests pile up. A
// breaker counts failures in a row; at the limit it "opens" and calls fail
// at once for a short time. Then one trial call is let through: if it
// works the breaker closes, if not it opens again.
//
// A breaker belongs to one service. It never sends a call anywhere else:
// there is no fallback (a payment is never moved to another gateway).
package breaker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Defaults: five failures in a row open the breaker for 30 seconds.
const (
	DefaultFailures = 5
	DefaultOpenFor  = 30 * time.Second
)

// ErrOpen is returned, without calling the service, while a breaker is open.
var ErrOpen = errors.New("service unavailable: too many failures in a row, not calling it for a moment")

// Breaker guards one outside service. The zero value is not usable: make
// one with New.
type Breaker struct {
	name     string
	failures int
	openFor  time.Duration
	now      func() time.Time

	mu        sync.Mutex
	failed    int       // failures in a row
	openUntil time.Time // zero while closed
	trial     bool      // a trial call is in progress

	opened   atomic.Int64
	rejected atomic.Int64
}

// New makes a breaker for the named service that opens for openFor after
// failures failures in a row. now is the clock (nil means time.Now).
func New(name string, failures int, openFor time.Duration, now func() time.Time) *Breaker {
	if failures <= 0 {
		failures = DefaultFailures
	}
	if openFor <= 0 {
		openFor = DefaultOpenFor
	}
	if now == nil {
		now = time.Now
	}
	return &Breaker{name: name, failures: failures, openFor: openFor, now: now}
}

// Name is the service the breaker guards.
func (b *Breaker) Name() string { return b.name }

// Allow says whether a call may be made now. A nil answer must be followed
// by exactly one Record.
func (b *Breaker) Allow() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.openUntil.IsZero() {
		return nil
	}
	// Open: nothing until the time is up, then one trial call at a time.
	if b.now().Before(b.openUntil) || b.trial {
		b.rejected.Add(1)
		return fmt.Errorf("%s: %w", b.name, ErrOpen)
	}
	b.trial = true
	return nil
}

// Record takes the result of a call that Allow let through.
func (b *Breaker) Record(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	trial := b.trial
	b.trial = false
	if ok {
		b.failed, b.openUntil = 0, time.Time{}
		return
	}
	b.failed++
	if trial || b.failed >= b.failures {
		if b.openUntil.IsZero() {
			b.opened.Add(1)
		}
		b.openUntil = b.now().Add(b.openFor)
	}
}

// Forget takes back an Allow whose call says nothing about the service (the
// caller gave up before an answer came).
func (b *Breaker) Forget() {
	b.mu.Lock()
	b.trial = false
	b.mu.Unlock()
}

// Open reports whether calls are being refused right now.
func (b *Breaker) Open() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.openUntil.IsZero()
}

// Opened is how many times the breaker has opened; Rejected is how many
// calls it refused without calling the service.
func (b *Breaker) Opened() int64   { return b.opened.Load() }
func (b *Breaker) Rejected() int64 { return b.rejected.Load() }

// Client is an HTTP client for the service, guarded by the breaker. A call
// fails the service when no answer came (refused, timed out) or the answer
// was a 5xx. A 4xx is the service working and saying no. A call the caller
// cancelled counts as neither.
func (b *Breaker) Client(timeout time.Duration, next http.RoundTripper) *http.Client {
	if next == nil {
		next = http.DefaultTransport
	}
	return &http.Client{Timeout: timeout, Transport: &transport{b: b, next: next}}
}

type transport struct {
	b    *Breaker
	next http.RoundTripper
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.b.Allow(); err != nil {
		return nil, err
	}
	res, err := t.next.RoundTrip(req)
	switch {
	case err != nil && errors.Is(err, context.Canceled) && req.Context().Err() == context.Canceled:
		t.b.Forget()
	case err != nil:
		t.b.Record(false)
	default:
		t.b.Record(res.StatusCode < 500)
	}
	return res, err
}

// Set is the breakers of a process, for metrics and for building clients.
type Set struct {
	mu   sync.Mutex
	list []*Breaker
	now  func() time.Time
}

// NewSet makes an empty set; now is the clock its breakers use.
func NewSet(now func() time.Time) *Set { return &Set{now: now} }

// Client returns an HTTP client guarded by the breaker of the named
// service, which is made with the default limits the first time the name is
// used: every client of one service shares one breaker.
func (s *Set) Client(name string, timeout time.Duration) *http.Client {
	return s.Breaker(name).Client(timeout, nil)
}

// Breaker is the breaker of the named service, made on first use.
func (s *Set) Breaker(name string) *Breaker {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.list {
		if b.name == name {
			return b
		}
	}
	b := New(name, 0, 0, s.now)
	s.list = append(s.list, b)
	return b
}

// All is every breaker in the set, in the order they were made.
func (s *Set) All() []*Breaker {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*Breaker(nil), s.list...)
}
