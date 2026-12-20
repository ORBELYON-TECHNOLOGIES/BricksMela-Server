package loadtest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPercentile(t *testing.T) {
	ms := func(v ...int) []time.Duration {
		out := make([]time.Duration, len(v))
		for i, x := range v {
			out[i] = time.Duration(x) * time.Millisecond
		}
		return out
	}
	values := ms(5, 1, 4, 2, 3, 10, 9, 8, 7, 6)
	for p, want := range map[float64]int{50: 5, 90: 9, 95: 10, 99: 10, 100: 10, 0: 1} {
		if got := Percentile(values, p); got != time.Duration(want)*time.Millisecond {
			t.Errorf("p%v = %s, want %dms", p, got, want)
		}
	}
	if Percentile(nil, 95) != 0 {
		t.Error("empty input")
	}
	if serverTiming("app;dur=2.50") != 2500*time.Microsecond || serverTiming("") != 0 || serverTiming("app;dur=x") != 0 {
		t.Error("Server-Timing parsing")
	}
}

// A stand-in API: the run discovers places and listings, keeps the rate,
// counts each kind, reads the server time, and judges the targets; a slow
// answer is measured from when the request was due, not from when it left.
func TestRunKeepsRateAndJudges(t *testing.T) {
	var hits atomic.Int64
	var slowSuggest atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/locations/suggest"):
			if slowSuggest.Load() {
				w.Header().Set("Server-Timing", "app;dur=9.0")
			} else {
				w.Header().Set("Server-Timing", "app;dur=0.4")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]string{
				{"id": "loc:a", "name": "Salt Lake", "kind": "locality"}, {"id": "city:k", "name": "Kolkata", "kind": "city"}}})
		case r.URL.Path == "/v1/listings/search":
			w.Header().Set("Server-Timing", "app;dur=1.2")
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]string{{"id": "l1"}, {"id": "l2"}}, "nextCursor": "c1"})
		default:
			w.Header().Set("Server-Timing", "app;dur=0.8")
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	cfg := Config{BaseURL: srv.URL + "/v1", Rate: 300, Duration: 2 * time.Second, Warmup: 200 * time.Millisecond, Seed: 1}
	r, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if r.Sent < 594 || r.Dropped != 0 {
		t.Fatalf("sent %d (dropped %d) of 600", r.Sent, r.Dropped)
	}
	kinds := 0
	for _, s := range r.Kinds {
		if s.Requests > 0 {
			kinds++
		}
	}
	if kinds < len(mix) || len(r.Failures) != 0 {
		t.Fatalf("%d kinds used, failures %v\n%s", kinds, r.Failures, r)
	}
	// A suggestion target missed is reported.
	slowSuggest.Store(true)
	r, err = Run(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Failures) == 0 || !strings.Contains(r.String(), "place suggestions: server p95") {
		t.Fatalf("a missed target was not reported:\n%s", r)
	}
}
