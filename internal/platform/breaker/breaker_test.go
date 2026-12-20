package breaker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// service is a stand-in outside service whose answer a test chooses.
type service struct {
	*httptest.Server
	status atomic.Int64
	calls  atomic.Int64
}

func newService(t *testing.T) *service {
	s := &service{}
	s.status.Store(http.StatusOK)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.calls.Add(1)
		w.WriteHeader(int(s.status.Load()))
	}))
	t.Cleanup(s.Close)
	return s
}

func get(t *testing.T, c *http.Client, url string) (int, error) {
	t.Helper()
	res, err := c.Get(url)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	return res.StatusCode, nil
}

// Five failures in a row open the breaker: further calls fail at once and
// never reach the service. After the open time one trial call goes through;
// if it fails the breaker stays open, if it works the breaker closes.
func TestOpensAfterFailuresAndRecovers(t *testing.T) {
	ck := &clock{t: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)}
	svc := newService(t)
	b := New("cashfree", 5, 30*time.Second, ck.now)
	c := b.Client(2*time.Second, nil)

	// Working, with a failure now and then: the count starts again after
	// every success, so it never opens.
	for i := range 12 {
		svc.status.Store(http.StatusOK)
		if i%3 == 0 {
			svc.status.Store(http.StatusBadGateway)
		}
		if _, err := get(t, c, svc.URL); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if b.Open() {
		t.Fatal("opened without five failures in a row")
	}

	svc.status.Store(http.StatusServiceUnavailable)
	for i := range 5 {
		if code, err := get(t, c, svc.URL); err != nil || code != http.StatusServiceUnavailable {
			t.Fatalf("failing call %d: %d %v", i, code, err)
		}
	}
	if !b.Open() || b.Opened() != 1 {
		t.Fatalf("after five failures: open %v, opened %d times", b.Open(), b.Opened())
	}
	reached := svc.calls.Load()
	for range 20 {
		if _, err := get(t, c, svc.URL); !errors.Is(err, ErrOpen) {
			t.Fatalf("while open: %v, want ErrOpen", err)
		}
	}
	if svc.calls.Load() != reached || b.Rejected() != 20 {
		t.Fatalf("while open the service was called %d more times, %d refused", svc.calls.Load()-reached, b.Rejected())
	}

	// The time is up but the service is still down: one trial, open again.
	ck.advance(31 * time.Second)
	if code, err := get(t, c, svc.URL); err != nil || code != http.StatusServiceUnavailable {
		t.Fatalf("trial call: %d %v", code, err)
	}
	if _, err := get(t, c, svc.URL); !errors.Is(err, ErrOpen) {
		t.Fatalf("after a failed trial: %v, want ErrOpen", err)
	}
	if svc.calls.Load() != reached+1 {
		t.Fatalf("a failed trial let %d calls through, want 1", svc.calls.Load()-reached)
	}

	// The service is back: the next trial closes the breaker.
	svc.status.Store(http.StatusOK)
	ck.advance(31 * time.Second)
	for i := range 3 {
		if code, err := get(t, c, svc.URL); err != nil || code != http.StatusOK {
			t.Fatalf("after recovery, call %d: %d %v", i, code, err)
		}
	}
	if b.Open() || b.Opened() != 1 {
		t.Fatalf("after recovery: open %v, opened %d times", b.Open(), b.Opened())
	}
}

// What counts as the service failing: no answer, or a 5xx. A 4xx is the
// service working, and a call the caller cancelled says nothing about it.
func TestWhatCountsAsAFailure(t *testing.T) {
	svc := newService(t)
	b := New("zeptomail", 3, time.Minute, nil)
	c := b.Client(2*time.Second, nil)

	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusTooManyRequests} {
		svc.status.Store(int64(code))
		for range 5 {
			if _, err := get(t, c, svc.URL); err != nil {
				t.Fatal(err)
			}
		}
	}
	if b.Open() {
		t.Fatal("4xx answers opened the breaker")
	}

	// Cancelled by the caller before the call: not the service's failure.
	for range 5 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, svc.URL, nil)
		if _, err := c.Do(req); err == nil {
			t.Fatal("a cancelled call succeeded")
		}
	}
	if b.Open() {
		t.Fatal("calls the caller cancelled opened the breaker")
	}

	// No answer at all (nothing listens there any more): a failure.
	gone := newService(t)
	url := gone.URL
	gone.Close()
	for range 3 {
		if _, err := get(t, c, url); err == nil || errors.Is(err, ErrOpen) {
			t.Fatalf("call to a closed port: %v", err)
		}
	}
	if !b.Open() {
		t.Fatal("three unanswered calls did not open the breaker")
	}
}

// While open and after the time is up, many callers at once get one trial
// between them.
func TestOneTrialAtATime(t *testing.T) {
	ck := &clock{t: time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)}
	b := New("fcm", 1, 10*time.Second, ck.now)
	if err := b.Allow(); err != nil {
		t.Fatal(err)
	}
	b.Record(false)
	ck.advance(11 * time.Second)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.Allow() == nil {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 1 {
		t.Fatalf("%d trial calls allowed at once, want 1", allowed.Load())
	}
	b.Record(true)
	if b.Open() || b.Allow() != nil {
		t.Fatal("a successful trial did not close the breaker")
	}
}

// A set keeps its breakers apart: one service failing does not stop calls
// to another.
func TestBreakersAreSeparate(t *testing.T) {
	down, up := newService(t), newService(t)
	down.status.Store(http.StatusInternalServerError)
	set := NewSet(nil)
	a, c := set.Client("cashfree", 2*time.Second), set.Client("zeptomail", 2*time.Second)
	for range DefaultFailures {
		if _, err := get(t, a, down.URL); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := get(t, a, down.URL); !errors.Is(err, ErrOpen) {
		t.Fatalf("the failing service: %v, want ErrOpen", err)
	}
	if code, err := get(t, c, up.URL); err != nil || code != http.StatusOK {
		t.Fatalf("the working service: %d %v", code, err)
	}
	all := set.All()
	if len(all) != 2 || all[0].Name() != "cashfree" || !all[0].Open() || all[1].Name() != "zeptomail" || all[1].Open() {
		t.Fatalf("set state: %d breakers", len(all))
	}
}
