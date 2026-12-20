package app_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// When the API is told to stop, /readyz answers "not ready" at once while
// the listener is still open and other requests are still served; only
// after the drain time does the listener close (AVAIL-02).
func TestReadinessFailsAsShutdownBegins(t *testing.T) {
	e := apptest.New(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	srv := &http.Server{Handler: e.App.Handler(), ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	const drain = 1500 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- e.App.Serve(ctx, srv, ln, drain, 5*time.Second) }()

	// A new connection each time, as a balancer's check makes.
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	status := func(path string) (int, error) {
		res, err := client.Get(base + path)
		if err != nil {
			return 0, err
		}
		res.Body.Close()
		return res.StatusCode, nil
	}
	if code, err := status("/readyz"); err != nil || code != http.StatusNoContent {
		t.Fatalf("ready before the stop: %d %v", code, err)
	}

	began := time.Now()
	stop()
	// Not ready within a moment of the signal, long before the listener closes.
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		code, err := status("/readyz")
		if err == nil && code == http.StatusServiceUnavailable {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("/readyz still answers %d (%v) %s after the stop", code, err, time.Since(began))
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Still serving: liveness and an ordinary request are answered.
	if code, err := status("/healthz"); err != nil || code != http.StatusNoContent {
		t.Fatalf("liveness while draining: %d %v", code, err)
	}
	if code, err := status("/v1/config"); err != nil || code != http.StatusOK {
		t.Fatalf("a request while draining: %d %v", code, err)
	}
	if since := time.Since(began); since >= drain {
		t.Fatalf("the checks took %s, longer than the drain time: nothing was shown", since)
	}

	select {
	case err := <-done:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not stop")
	}
	if since := time.Since(began); since < drain {
		t.Fatalf("stopped after %s, before the drain time %s", since, drain)
	}
	if _, err := status("/healthz"); err == nil {
		t.Fatal("the listener is still open after the stop")
	}
}
