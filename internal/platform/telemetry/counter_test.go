package telemetry

import (
	"bytes"
	"strings"
	"sync"
	"testing"
)

// A counter with labels: counted from many goroutines, written in a stable
// order, absent until something is counted, and safe to use when nil.
func TestCounter(t *testing.T) {
	m := NewMetrics()
	c := m.Counter("bm_test_events_total", "Test events.", "gateway", "outcome")
	var out bytes.Buffer
	m.Write(&out)
	if strings.Contains(out.String(), "bm_test_events_total") {
		t.Fatal("a counter with nothing counted is written")
	}
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Inc("cashfree", "processed")
			c.Add(2, "cashfree", "failed")
		}()
	}
	wg.Wait()
	c.Inc("a\"b\nc", "x") // a value is escaped, never able to break the format
	if c.Value("cashfree", "processed") != 50 || c.Value("cashfree", "failed") != 100 || c.Value("razorpay", "processed") != 0 {
		t.Fatalf("values: %d, %d", c.Value("cashfree", "processed"), c.Value("cashfree", "failed"))
	}
	out.Reset()
	m.Write(&out)
	want := "# HELP bm_test_events_total Test events.\n# TYPE bm_test_events_total counter\n" +
		"bm_test_events_total{gateway=\"a\\\"b\\nc\",outcome=\"x\"} 1\n" +
		"bm_test_events_total{gateway=\"cashfree\",outcome=\"failed\"} 100\n" +
		"bm_test_events_total{gateway=\"cashfree\",outcome=\"processed\"} 50\n"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("written:\n%s\nwant it to contain:\n%s", out.String(), want)
	}

	var none *Counter
	none.Inc("x")
	none.Add(5, "x")
	if none.Value("x") != 0 {
		t.Fatal("a nil counter counted")
	}

	m.Labelled("bm_test_open", "Open.", "gauge", "provider", func() map[string]float64 { return map[string]float64{"b": 1, "a": 0} })
	out.Reset()
	m.Write(&out)
	if !strings.Contains(out.String(), "# TYPE bm_test_open gauge\nbm_test_open{provider=\"a\"} 0\nbm_test_open{provider=\"b\"} 1\n") {
		t.Fatalf("labelled gauge:\n%s", out.String())
	}
}
