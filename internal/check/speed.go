package check

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"sort"
	"time"

	"bricksmela/backend/internal/loadtest"
)

// timed is one address Speed measures.
type timed struct {
	id   string
	name string
	path string
	// more are further addresses of the same kind; the requests take
	// them in turn after path.
	more []string
	// kind names the SRS target for the API's own time, when there is one.
	kind loadtest.Kind
	// guarded marks an address the scraping limit counts.
	guarded bool
}

// sample is the outcome of timing one address several times.
type sample struct {
	total  []float64 // whole request, milliseconds
	server []float64 // inside the API, milliseconds
	failed int
	// limited counts answers the rate limit gave; they are left out.
	limited int
	// off counts answers of a feature that is switched off in Settings.
	off int
}

func millis(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// percentile is the p-th percentile (0 to 100) of values, nearest rank.
func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	s := append([]float64(nil), values...)
	sort.Float64s(s)
	rank := int(p/100*float64(len(s))+0.999999) - 1
	return s[min(max(rank, 0), len(s)-1)]
}

// instant is the time within which an answer feels immediate to a person, in
// milliseconds (Google's RAIL model).
const instant = 100.0

// RestTail records how slow the slow requests are while the server is at
// rest. They are judged in milliseconds, against the 100 ms a person takes
// as instant and the second after which attention wanders (Google's RAIL
// model), and not as a multiple of the typical request: a server whose
// typical answer takes 12 ms is not to be marked down for being fast.
func RestTail(r *Report, p50, p99 float64) {
	if p50 <= 0 {
		return
	}
	res := r.Grade(Smoothness, "rest.tail", "At rest, the slow requests (p99)", p99, instant, 1000, "ms")
	if res.Status != Pass {
		r.Note("at rest the slow requests (p99, %s) took %.1f times the typical one (p50, %s)", ms(p99), p99/p50, ms(p50))
	}
}

// time requests one address n times, one after the other with a short
// pause: the server is measured at rest, far under its rate limits. Given
// several addresses of one kind, it takes them in turn.
func (l *Live) time(ctx context.Context, base string, n int, paths ...string) sample {
	var s sample
	for i := range n + 2 {
		a := l.send(ctx, request{url: base + paths[i%len(paths)], device: l.device("speed")})
		// The first two fill caches and open the connection.
		if i >= 2 {
			switch {
			case a.status == http.StatusTooManyRequests:
				s.limited++
			case a.featureOff():
				s.off++
			case a.err != nil || a.status >= 400:
				s.failed++
			default:
				s.total = append(s.total, millis(a.took))
				if a.server > 0 {
					s.server = append(s.server, millis(a.server))
				}
			}
		}
		select {
		case <-ctx.Done():
			return s
		case <-time.After(40 * time.Millisecond):
		}
	}
	return s
}

// cold is the time to the first byte on a connection opened for the
// request: name lookup, TCP, TLS and the answer.
func (l *Live) cold(ctx context.Context) (float64, bool) {
	var times []float64
	for range 5 {
		transport := &http.Transport{DisableKeepAlives: true, ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}
		client := &http.Client{Transport: transport, Timeout: 15 * time.Second}
		var first time.Time
		trace := &httptrace.ClientTrace{GotFirstResponseByte: func() { first = time.Now() }}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, l.Public+"/v1/config", nil)
		if err != nil {
			return 0, false
		}
		req.Header.Set("X-Device-Id", l.device("speed"))
		start := time.Now()
		res, err := client.Do(req)
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK && !first.IsZero() {
				times = append(times, millis(first.Sub(start)))
			}
		}
		transport.CloseIdleConnections()
	}
	if len(times) == 0 {
		return 0, false
	}
	return percentile(times, 50), true
}

// Speed times the addresses the app opens before sign-in, through the
// public address and on each instance directly, with the server at rest.
func (l *Live) Speed(ctx context.Context) *Report {
	r := NewReport("speed")
	n := l.Samples
	if n <= 0 {
		n = 30
	}
	first := l.send(ctx, request{url: l.Public + "/healthz", device: l.device("speed")})
	if first.challenged() {
		r.Skipped(Speed, "reach", "The public address answers", "Cloudflare challenged the request as a robot's; allow this server's address in Cloudflare")
		return r
	}
	if !r.Check(Speed, "reach", "The public address answers", first.status == http.StatusNoContent, first.said(), "204 from /healthz").ok() {
		return r
	}
	f := l.discover(ctx, l.device("speed-discover"))
	list := []timed{
		{id: "config", name: "App settings", path: "/v1/config"},
		{id: "categories", name: "Categories", path: "/v1/catalog/categories"},
		{id: "amenities", name: "Amenities", path: "/v1/catalog/amenities"},
		{id: "regions", name: "States and cities", path: "/v1/locations/regions"},
		{id: "plans", name: "Plans", path: "/v1/plans?audience=tenant"},
		{id: "faq", name: "Help questions", path: "/v1/help/faq"},
		{id: "parse", name: "Reading a typed search", path: "/v1/search/parse?q=2+bhk+flat+under+20000"},
	}
	word := "ko"
	if f.word != "" {
		word = f.word
	}
	list = append(list, timed{id: "suggest", name: "Place suggestions", path: "/v1/locations/suggest?q=" + url.QueryEscape(word), kind: loadtest.Suggest})
	if f.city != "" {
		list = append(list, timed{id: "helpers", name: "Search helpers", path: "/v1/search/helpers?city=" + url.QueryEscape(f.city), kind: loadtest.Helpers})
	}
	if f.place != "" {
		place := url.QueryEscape(f.place)
		list = append(list,
			timed{id: "search", name: "Search, first page", path: "/v1/listings/search?placeId=" + place, guarded: true},
			timed{id: "count", name: "Live count", path: "/v1/listings/search/count?placeId=" + place, kind: loadtest.Count})
	} else {
		r.Skipped(Speed, "edge.search", "Search, first page", "the server suggests no place yet")
		r.Skipped(Speed, "edge.count", "Live count", "the server suggests no place yet")
	}
	if f.listing != "" {
		details := timed{id: "details", name: "Listing details", path: "/v1/listings/" + f.listing, guarded: true}
		for _, id := range f.listings {
			if id != f.listing {
				details.more = append(details.more, "/v1/listings/"+id)
			}
		}
		list = append(list, details)
	} else {
		r.Skipped(Speed, "edge.details", "Listing details", "no listing is live on this server yet")
	}

	var edge, server []float64
	failed, limited := 0, 0
	network := tcpSegments()
	for _, t := range list {
		count := n
		if t.guarded {
			count = min(n, guardedSamples)
		}
		s := l.time(ctx, l.Public, count, append([]string{t.path}, t.more...)...)
		failed, limited = failed+s.failed, limited+s.limited
		if len(s.total) == 0 {
			why := fmt.Sprintf("no usable answer: %d failed, %d rate limited", s.failed, s.limited)
			if s.off > 0 && s.failed == 0 && s.limited == 0 {
				why = "the feature is switched off in Settings"
			}
			r.Skipped(Speed, "edge."+t.id, t.name+", through Cloudflare (typical)", why)
			continue
		}
		edge = append(edge, s.total...)
		server = append(server, s.server...)
		// One address is timed 15 to 60 times. That is enough for its
		// typical time and too few for its slow tail: the 95th percentile
		// of 15 values is the slowest of them, one moment of the network.
		// The tail is judged below, on all addresses together.
		typical := percentile(s.total, 50)
		r.Set("speed.edge."+t.id+".p50_ms", typical)
		r.Grade(Speed, "edge."+t.id, t.name+", through Cloudflare (typical)", typical, 100, 800, "ms")
		if limit, ok := loadtest.Targets[t.kind]; ok && len(s.server) > 0 {
			// The SRS target is for the API's own time; four times the
			// target earns nothing.
			r.Grade(Speed, "server."+t.id, t.name+", inside the API (p95, SRS target)", percentile(s.server, 95), millis(limit), 4*millis(limit), "ms")
		}
	}
	// Nothing could be timed: the part has measured no speed, and the one
	// check that passed (the address answers) must not stand for it.
	if len(edge) == 0 {
		r.Check(Speed, "edge.all", "All of them together, through Cloudflare (p95)", false,
			fmt.Sprintf("no address could be timed: %d requests failed, %d were rate limited", failed, limited), "answers to time")
		return r
	}
	p50, p95, p99 := percentile(edge, 50), percentile(edge, 95), percentile(edge, 99)
	r.Set("speed.edge.p50_ms", p50)
	r.Set("speed.edge.p95_ms", p95)
	r.Set("speed.edge.p99_ms", p99)
	r.Set("speed.samples", float64(len(edge)))
	r.Grade(Speed, "edge.all", "All of them together, through Cloudflare (p95)", p95, 100, 800, "ms")
	if len(server) > 0 {
		sp95 := percentile(server, 95)
		r.Set("speed.server.p95_ms", sp95)
		r.Grade(Speed, "server.all", "All of them together, inside the API (p95)", sp95, 20, 200, "ms")
	}
	if cold, ok := l.cold(ctx); ok {
		r.Set("speed.edge.cold_ms", cold)
		r.Grade(Speed, "edge.cold", "First byte on a new connection, with name lookup and TLS", cold, 300, 1800, "ms")
	} else {
		r.Skipped(Speed, "edge.cold", "First byte on a new connection, with name lookup and TLS", "no new connection could be timed")
	}
	r.Check(Speed, "edge.protocol", "The edge speaks HTTP/2 or newer", first.proto != "HTTP/1.1" && first.proto != "HTTP/1.0", first.proto, "HTTP/2")

	// A fast server is not to be marked down for its own speed: when even
	// the slow requests are inside the 100 ms a person takes as instant
	// (Google's RAIL model), how many times the typical one they are says
	// nothing. Beyond that, the ratio is graded.
	RestTail(r, p50, p99)
	PathLoss(r, network, tcpSegments())
	if apdex, ok := Apdex(edge, failed); ok {
		r.Set("speed.apdex", apdex)
		r.GradeHigh(Smoothness, "rest.apdex", fmt.Sprintf("Apdex with a threshold of %.0f ms", ApdexT), apdex, 0.94, 0.5, "")
	}
	r.Check(Smoothness, "rest.failures", "No request failed while timing", failed == 0, fmt.Sprintf("%d failed", failed), "none")
	if limited > 0 {
		r.Note("%d timing request(s) answered 429 and were left out", limited)
	}

	var direct []float64
	for _, base := range l.Instances {
		for _, t := range list[:min(3, len(list))] {
			direct = append(direct, l.time(ctx, base, max(n/3, 5), t.path).total...)
		}
	}
	if len(direct) > 0 {
		d95 := percentile(direct, 95)
		r.Set("speed.instance.p95_ms", d95)
		r.Grade(Speed, "instance.all", "Asked directly on the private network, without Cloudflare (p95)", d95, 10, 100, "ms")
	} else if len(l.Instances) > 0 {
		r.Skipped(Speed, "instance.all", "Asked directly on the private network, without Cloudflare (p95)", "no instance answered")
	}
	r.Note("timed from the server's own network: the path to Cloudflare is the data centre's, not a phone's")
	return r
}
