package httpx

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Past the cap, a request waits briefly for a slot, then is refused at once
// with 503 and Retry-After; a slot freed in time admits the waiting request.
func TestAdmissionShedsLoad(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	h := Middleware(false, 5*time.Second)(Admission(2, 50*time.Millisecond)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		if r.URL.Path == "/slow" {
			<-release
		}
		w.WriteHeader(http.StatusNoContent)
	})))
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i := range 2 {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/slow", nil))
			codes[i] = rec.Code
		})
	}
	<-started
	<-started
	// Both slots taken: a third request is refused after the short wait.
	start := time.Now()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fast", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("over the cap: %d (Retry-After %q)", rec.Code, rec.Header().Get("Retry-After"))
	}
	if waited := time.Since(start); waited < 40*time.Millisecond || waited > time.Second {
		t.Fatalf("refused after %s, want about the 50 ms wait", waited)
	}
	// A slot freed within the wait admits the next request.
	go func() {
		time.Sleep(10 * time.Millisecond)
		release <- struct{}{}
	}()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/fast", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("a slot freed in time: %d", rec.Code)
	}
	close(release)
	wg.Wait()
	if codes[0] != http.StatusNoContent || codes[1] != http.StatusNoContent {
		t.Fatalf("admitted requests: %v", codes)
	}
}
