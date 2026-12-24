// Package telemetry gives every endpoint metrics (Prometheus text format,
// scraped by VictoriaMetrics from the internal port) and OpenTelemetry
// traces sent to Jaeger (OBS-01, section 32.4).
package telemetry

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Latency buckets in seconds: the targets of section 22 sit between 1 ms
// and 300 ms.
var buckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5}

type seriesKey struct {
	method, route, class string
}

type series struct {
	count  atomic.Int64
	sumNs  atomic.Int64
	bucket []atomic.Int64 // cumulative counts are computed when written
}

// Metrics counts requests and their latency per method, route pattern and
// status class (2xx, 4xx, 5xx). Routes are patterns ("/v1/listings/{id}"),
// so the number of series stays small whatever the traffic.
type Metrics struct {
	mu       sync.RWMutex
	series   map[seriesKey]*series
	gauges   []gauge
	counters []*Counter
	labelled []labelled
	start    time.Time
}

// Counter is a count that only goes up, split by its labels. Label values
// are fixed words chosen in the code (an outcome, a provider name): never
// anything about a person, an order or a payment, so the number of series
// stays small and nothing personal reaches the metrics.
type Counter struct {
	name, help string
	labels     []string
	mu         sync.RWMutex
	values     map[string]*atomic.Int64 // by rendered labels: a="x",b="y"
}

// Counter adds a counter with the named labels. A combination of label
// values appears in the output once it was counted.
func (m *Metrics) Counter(name, help string, labels ...string) *Counter {
	c := &Counter{name: name, help: help, labels: labels, values: map[string]*atomic.Int64{}}
	m.mu.Lock()
	m.counters = append(m.counters, c)
	m.mu.Unlock()
	return c
}

func (c *Counter) key(values []string) string {
	var b strings.Builder
	for i, l := range c.labels {
		if i > 0 {
			b.WriteByte(',')
		}
		v := ""
		if i < len(values) {
			v = values[i]
		}
		b.WriteString(l + "=" + esc(v))
	}
	return b.String()
}

// Add counts n more under the label values, given in the labels' order. A
// nil counter counts nothing, so code that counts needs no check when
// metrics are not set up.
func (c *Counter) Add(n int64, values ...string) {
	if c == nil {
		return
	}
	k := c.key(values)
	c.mu.RLock()
	v := c.values[k]
	c.mu.RUnlock()
	if v == nil {
		c.mu.Lock()
		if v = c.values[k]; v == nil {
			v = &atomic.Int64{}
			c.values[k] = v
		}
		c.mu.Unlock()
	}
	v.Add(n)
}

// Inc counts one more under the label values.
func (c *Counter) Inc(values ...string) { c.Add(1, values...) }

// Value is the count so far under the label values.
func (c *Counter) Value(values ...string) int64 {
	if c == nil {
		return 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if v := c.values[c.key(values)]; v != nil {
		return v.Load()
	}
	return 0
}

func (c *Counter) write(w io.Writer) {
	c.mu.RLock()
	keys := make([]string, 0, len(c.values))
	for k := range c.values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	lines := make([]string, len(keys))
	for i, k := range keys {
		lines[i] = fmt.Sprintf("%s{%s} %d\n", c.name, k, c.values[k].Load())
	}
	c.mu.RUnlock()
	if len(lines) == 0 {
		return
	}
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", c.name, c.help, c.name)
	for _, l := range lines {
		fmt.Fprint(w, l)
	}
}

type labelled struct {
	name, help, kind, label string
	read                    func() map[string]float64
}

// Labelled adds values read at each scrape, one line per label value; kind
// is "gauge" or "counter".
func (m *Metrics) Labelled(name, help, kind, label string, read func() map[string]float64) {
	m.mu.Lock()
	m.labelled = append(m.labelled, labelled{name, help, kind, label, read})
	m.mu.Unlock()
}

func writeLabelled(w io.Writer, name, help, kind, label string, values map[string]float64) {
	if len(values) == 0 {
		return
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
	for _, k := range keys {
		fmt.Fprintf(w, "%s{%s=%s} %g\n", name, label, esc(k), values[k])
	}
}

type gauge struct {
	name, help string
	read       func() (float64, bool)
}

// Gauge adds a value read at each scrape; ok false leaves it out.
func (m *Metrics) Gauge(name, help string, read func() (float64, bool)) {
	m.mu.Lock()
	m.gauges = append(m.gauges, gauge{name, help, read})
	m.mu.Unlock()
}

// NewMetrics returns an empty set of metrics.
func NewMetrics() *Metrics {
	return &Metrics{series: map[seriesKey]*series{}, start: time.Now()}
}

// classOff is the status of an answer that says a service is not connected
// on this server or is switched off. It is a 503 on the wire and a decision,
// not a fault: counted here, it stays out of the server errors ("5xx") that
// the alerts and the error budget are made of.
const classOff = "off"

func statusClass(code int) string {
	switch {
	case code >= 500:
		return "5xx"
	case code >= 400:
		return "4xx"
	case code >= 300:
		return "3xx"
	default:
		return "2xx"
	}
}

// MethodLabel is the method as metrics and traces name it. The method of a
// request is any word the client chooses to send; kept as it came, each new
// word would open a new series that is held and exported for as long as the
// process runs.
func MethodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return method
	}
	return "OTHER"
}

// Observe records one request.
func (m *Metrics) Observe(method, route string, status int, d time.Duration) {
	m.observe(method, route, statusClass(status), d)
}

func (m *Metrics) observe(method, route, class string, d time.Duration) {
	if route == "" {
		route = "unmatched"
	}
	k := seriesKey{MethodLabel(method), route, class}
	m.mu.RLock()
	s := m.series[k]
	m.mu.RUnlock()
	if s == nil {
		m.mu.Lock()
		if s = m.series[k]; s == nil {
			s = &series{bucket: make([]atomic.Int64, len(buckets))}
			m.series[k] = s
		}
		m.mu.Unlock()
	}
	s.count.Add(1)
	s.sumNs.Add(int64(d))
	sec := d.Seconds()
	for i, b := range buckets {
		if sec <= b {
			s.bucket[i].Add(1)
			break
		}
	}
}

func esc(v string) string { return strconv.Quote(v) }

// Write writes the Prometheus text exposition format.
func (m *Metrics) Write(w io.Writer) {
	m.mu.RLock()
	keys := make([]seriesKey, 0, len(m.series))
	for k := range m.series {
		keys = append(keys, k)
	}
	m.mu.RUnlock()
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.route != b.route {
			return a.route < b.route
		}
		if a.method != b.method {
			return a.method < b.method
		}
		return a.class < b.class
	})
	fmt.Fprintln(w, "# HELP bm_http_requests_total Requests by method, route and status class; off is a 503 of a service that is not connected or is switched off.")
	fmt.Fprintln(w, "# TYPE bm_http_requests_total counter")
	for _, k := range keys {
		m.mu.RLock()
		s := m.series[k]
		m.mu.RUnlock()
		fmt.Fprintf(w, "bm_http_requests_total{method=%s,route=%s,status=%s} %d\n", esc(k.method), esc(k.route), esc(k.class), s.count.Load())
	}
	fmt.Fprintln(w, "# HELP bm_http_request_duration_seconds Request latency.")
	fmt.Fprintln(w, "# TYPE bm_http_request_duration_seconds histogram")
	for _, k := range keys {
		m.mu.RLock()
		s := m.series[k]
		m.mu.RUnlock()
		labels := fmt.Sprintf("method=%s,route=%s,status=%s", esc(k.method), esc(k.route), esc(k.class))
		var cum int64
		for i, b := range buckets {
			cum += s.bucket[i].Load()
			fmt.Fprintf(w, "bm_http_request_duration_seconds_bucket{%s,le=%q} %d\n", labels, strconv.FormatFloat(b, 'f', -1, 64), cum)
		}
		count := s.count.Load()
		fmt.Fprintf(w, "bm_http_request_duration_seconds_bucket{%s,le=\"+Inf\"} %d\n", labels, count)
		fmt.Fprintf(w, "bm_http_request_duration_seconds_sum{%s} %g\n", labels, float64(s.sumNs.Load())/1e9)
		fmt.Fprintf(w, "bm_http_request_duration_seconds_count{%s} %d\n", labels, count)
	}
	m.mu.RLock()
	gauges := append([]gauge(nil), m.gauges...)
	m.mu.RUnlock()
	for _, g := range gauges {
		if v, ok := g.read(); ok {
			fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %g\n", g.name, g.help, g.name, g.name, v)
		}
	}
	m.mu.RLock()
	counters := append([]*Counter(nil), m.counters...)
	sets := append([]labelled(nil), m.labelled...)
	m.mu.RUnlock()
	for _, c := range counters {
		c.write(w)
	}
	for _, l := range sets {
		writeLabelled(w, l.name, l.help, l.kind, l.label, l.read())
	}
	fmt.Fprintln(w, "# HELP bm_process_uptime_seconds Seconds since the process started.")
	fmt.Fprintln(w, "# TYPE bm_process_uptime_seconds gauge")
	fmt.Fprintf(w, "bm_process_uptime_seconds %g\n", time.Since(m.start).Seconds())
}

// ServeHTTP serves the metrics (internal port only).
func (m *Metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	m.Write(w)
}
