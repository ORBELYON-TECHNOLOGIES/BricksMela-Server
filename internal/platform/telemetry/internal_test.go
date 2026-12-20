package telemetry

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"testing"
)

// TestInternalPort covers OBS-01 for both programs: the internal port serves
// the metrics with the runtime's gauges, and the Go profiles.
func TestInternalPort(t *testing.T) {
	m := NewMetrics()
	m.Runtime()
	srv := httptest.NewServer(InternalHandler(m))
	defer srv.Close()
	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	code, body := get("/metrics")
	if code != http.StatusOK {
		t.Fatalf("/metrics: %d", code)
	}
	for _, name := range []string{"bm_go_goroutines", "bm_go_heap_live_bytes", "bm_go_memory_total_bytes", "bm_go_gc_cycles_total", "bm_go_gc_cpu_seconds_total"} {
		found := regexp.MustCompile(`(?m)^` + name + ` (\S+)$`).FindStringSubmatch(body)
		if found == nil {
			t.Fatalf("%s is not in the metrics:\n%s", name, body)
		}
		v, err := strconv.ParseFloat(found[1], 64)
		if err != nil || v < 0 {
			t.Fatalf("%s = %q", name, found[1])
		}
		if (name == "bm_go_goroutines" || name == "bm_go_heap_live_bytes" || name == "bm_go_memory_total_bytes") && v <= 0 {
			t.Fatalf("%s = %v, want a positive figure", name, v)
		}
	}
	if code, body := get("/debug/pprof/goroutine?debug=1"); code != http.StatusOK || body == "" {
		t.Fatalf("goroutine profile: %d", code)
	}
	if code, _ := get("/debug/pprof/heap"); code != http.StatusOK {
		t.Fatalf("heap profile: %d", code)
	}
	if code, _ := get("/v1/listings"); code != http.StatusNotFound {
		t.Fatalf("the internal port answered an API path: %d", code)
	}
}
