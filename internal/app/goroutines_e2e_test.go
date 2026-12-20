package app_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	listingjobs "bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/platform/jobs"
)

// goroutines returns every goroutine running now, by its number, with its
// stack as the runtime prints it.
func goroutines() map[int]string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	out := map[int]string{}
	header := regexp.MustCompile(`^goroutine (\d+) `)
	for _, g := range strings.Split(string(buf), "\n\n") {
		if m := header.FindStringSubmatch(g); m != nil {
			id, _ := strconv.Atoi(m[1])
			out[id] = g
		}
	}
	return out
}

// The API and the worker are started the way cmd/api and cmd/worker start
// them, used, and stopped the way a deploy stops them. Every goroutine they
// started must be gone afterwards: one left behind per start, per request
// or per job is a leak that grows until the process is restarted.
func TestNoGoroutinesLeftAfterStop(t *testing.T) {
	// Connections kept open by earlier tests' clients are not this test's.
	http.DefaultClient.CloseIdleConnections()
	before := goroutines()
	var served, worked int
	peak := 0

	t.Run("start, use and stop", func(t *testing.T) {
		e := apptest.New(t)
		ctx, stop := context.WithCancel(context.Background())
		defer stop()

		// The API: background watchers, then a real listener.
		e.App.Watch(ctx)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: e.App.Handler(), ReadHeaderTimeout: 5 * time.Second}
		serveDone := make(chan error, 1)
		go func() { serveDone <- e.App.Serve(ctx, srv, ln, 0, 10*time.Second) }()

		// Use the API: the flows of the other tests (sign-up, a listing
		// published, a plan bought and paid) and plain requests on the real
		// listener over kept-alive connections. The worker is not running
		// yet: those flows work their own jobs in a fixed order, and a second
		// worker would take jobs from under them.
		seedPlace(t, e)
		owner := signUp(t, e, "owner", "owner@example.com", "Asha Roy")
		listing := publishListing(t, e, owner, "Asha Roy")
		tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
		buy(t, e, tenant, "tenant30")
		tenant.Do(http.MethodGet, "/listings/"+listing, nil, "").Must(t, http.StatusOK)
		client := &http.Client{Timeout: 10 * time.Second}
		base := "http://" + ln.Addr().String()
		for i := range 200 {
			path := []string{"/healthz", "/readyz", "/v1/listings/" + listing, "/v1/nowhere"}[i%4]
			res, err := client.Get(base + path)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			served++
		}

		// The worker, as cmd/worker starts it: River's client with every
		// job and the periodic ones, which all run once at start. It also
		// works what the flows left in the queue and two jobs added here.
		for _, id := range []string{"01936b2f-0000-7000-8000-00000000bbb1", listing} {
			if err := e.App.D.Jobs.Insert(ctx, listingjobs.CoverSyncArgs{ListingID: id}, nil); err != nil {
				t.Fatal(err)
			}
		}
		workers, periodic, _ := e.App.Workers()
		worker, err := jobs.NewWorker(e.App.D.Pool, workers, periodic)
		if err != nil {
			t.Fatal(err)
		}
		if err := worker.Start(ctx); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(30 * time.Second)
		for {
			var waiting, done int
			if err := e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE state IN ('available', 'running')),
				count(*) FILTER (WHERE state = 'completed') FROM river_job`).Scan(&waiting, &done); err != nil {
				t.Fatal(err)
			}
			worked = done
			if (waiting == 0 && done >= 2) || time.Now().After(deadline) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if worked < 2 {
			t.Fatalf("the worker completed %d jobs", worked)
		}
		peak = len(goroutines())

		// Stop, as on SIGTERM: the worker finishes its jobs, the API stops
		// taking requests and lets those in flight end.
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := worker.Stop(stopCtx); err != nil {
			t.Fatalf("worker stop: %v", err)
		}
		stop()
		if err := <-serveDone; err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("serve: %v", err)
		}
		e.App.Close(stopCtx)
		client.CloseIdleConnections()
		// The database pool, Redis and the stand-in services close as this
		// subtest ends (its cleanups), as the programs close them on exit.
	})
	if t.Failed() {
		return
	}

	// Goroutines end a moment after what they wait for is closed: give them
	// time, then name every one that was not there before.
	var left []string
	for end := time.Now().Add(10 * time.Second); ; {
		left = left[:0]
		for id, stack := range goroutines() {
			if _, was := before[id]; !was {
				left = append(left, stack)
			}
		}
		if len(left) == 0 || time.Now().After(end) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("goroutines: %d before, %d at the peak, %d new ones left after stop; %d requests served on the listener, %d jobs worked",
		len(before), peak, len(left), served, worked)
	if len(left) > 0 {
		sort.Strings(left)
		t.Fatalf("%d goroutines started by the application are still running after stop:\n\n%s", len(left), strings.Join(left, "\n\n"))
	}
}
