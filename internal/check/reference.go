package check

import (
	"fmt"
	"math"
)

// Reference is a target a large technology company has published, and the
// measurement of this server it is compared with. The numbers are what those
// companies state in public documents. None of them is a measurement of
// their systems, and several are examples or contract terms, which Basis
// says for each.
type Reference struct {
	Company string
	Name    string
	// Basis says what kind of statement the number is.
	Basis  string
	Source string
	// Target is the number in the reader's words.
	Target string
	// Value names the measurement compared with it.
	Value string
	// Limit is the target in the unit of Value. HigherIsBetter is true for
	// availability and false for times.
	Limit          float64
	HigherIsBetter bool
	Unit           string
	// What says what the measurement of this server is.
	What string
}

// References are the published targets on the certificate. Each was read
// from its source in December 2026.
var References = []Reference{
	{Company: "Google", Name: "RAIL model, response", Basis: "design guideline for web pages",
		Source: "https://web.dev/articles/rail", Target: "handle a user's input within 50 ms, so the answer shows within 100 ms",
		Value: "speed.server.p95_ms", Limit: 50, Unit: "ms", What: "time inside the API, 95th percentile"},
	{Company: "Google", Name: "RAIL model, visible answer", Basis: "design guideline for web pages",
		Source: "https://web.dev/articles/rail", Target: "show the answer within 100 ms",
		Value: "speed.edge.p95_ms", Limit: 100, Unit: "ms", What: "full request through Cloudflare, 95th percentile"},
	{Company: "Google", Name: "Time to first byte", Basis: "web.dev guidance, called a rough guide there",
		Source: "https://web.dev/articles/ttfb", Target: "0.8 s or less is good, over 1.8 s is poor",
		Value: "speed.edge.cold_ms", Limit: 800, Unit: "ms", What: "first byte on a new connection, with name lookup and TLS"},
	{Company: "Google", Name: "SRE book, latency objective", Basis: "an example objective in the book, not a product commitment",
		Source: "https://sre.google/sre-book/service-level-objectives/", Target: "99.9% of calls complete in less than 100 ms",
		Value: "load.high.p999_ms", Limit: 100, Unit: "ms", What: "99.9th percentile at the high load step"},
	{Company: "Amazon", Name: "Dynamo paper, service agreement", Basis: "an example of an internal agreement in the 2007 paper",
		Source: "https://www.allthingsdistributed.com/files/amazon-dynamo-sosp2007.pdf",
		Target: "answer within 300 ms for 99.9% of requests at a peak of 500 requests per second",
		Value:  "load.normal.p999_ms", Limit: 300, Unit: "ms", What: "99.9th percentile at 500 requests per second"},
	{Company: "Amazon", Name: "EC2, one instance", Basis: "service agreement, backed by credits",
		Source: "https://aws.amazon.com/compute/sla/", Target: "99.5% uptime in a month",
		Value: "health.availability_pct", Limit: 99.5, HigherIsBetter: true, Unit: "%", What: "share of time the API answered, as monitoring recorded it"},
	{Company: "Google", Name: "Compute Engine, one instance", Basis: "service agreement, backed by credits",
		Source: "https://cloud.google.com/compute/sla", Target: "99.9% uptime in a month",
		Value: "health.availability_pct", Limit: 99.9, HigherIsBetter: true, Unit: "%", What: "share of time the API answered, as monitoring recorded it"},
	{Company: "Amazon", Name: "API Gateway", Basis: "service agreement, backed by credits",
		Source: "https://aws.amazon.com/api-gateway/sla/", Target: "99.95% uptime in a month",
		Value: "health.availability_pct", Limit: 99.95, HigherIsBetter: true, Unit: "%", What: "share of time the API answered, as monitoring recorded it"},
	{Company: "Amazon and Google", Name: "Several zones (EC2 region, Compute Engine multi-zone)", Basis: "service agreements, backed by credits",
		Source: "https://aws.amazon.com/compute/sla/ and https://cloud.google.com/compute/sla", Target: "99.99% uptime in a month",
		Value: "health.availability_pct", Limit: 99.99, HigherIsBetter: true, Unit: "%", What: "share of time the API answered, as monitoring recorded it"},
}

// Compared is one reference set against this server.
type Compared struct {
	Reference
	Measured bool
	Got      float64
	Met      bool
	// Closeness is 100 when the target is met, and otherwise how near the
	// measurement is: the target over the measurement for times, the
	// allowed downtime over the measured downtime for availability.
	Closeness float64
}

// Compare sets every reference against the measurements of a run.
func Compare(values map[string]float64) []Compared {
	out := make([]Compared, 0, len(References))
	for _, ref := range References {
		c := Compared{Reference: ref}
		got, ok := values[ref.Value]
		if !ok || math.IsNaN(got) {
			out = append(out, c)
			continue
		}
		c.Measured, c.Got = true, got
		if ref.HigherIsBetter {
			c.Met = got >= ref.Limit
			allowed, down := 100-ref.Limit, 100-got
			switch {
			case c.Met:
				c.Closeness = 100
			case down > 0:
				c.Closeness = 100 * allowed / down
			}
		} else {
			c.Met = got <= ref.Limit
			switch {
			case c.Met:
				c.Closeness = 100
			case got > 0:
				c.Closeness = 100 * ref.Limit / got
			}
		}
		out = append(out, c)
	}
	return out
}

// Closeness sums the comparison up: how many of the measured targets are
// met, and the mean closeness over them. With nothing measured ok is false.
func Closeness(list []Compared) (met, measured int, mean float64, ok bool) {
	var sum float64
	for _, c := range list {
		if !c.Measured {
			continue
		}
		measured++
		sum += c.Closeness
		if c.Met {
			met++
		}
	}
	if measured == 0 {
		return 0, 0, 0, false
	}
	return met, measured, sum / float64(measured), true
}

// ApdexT is the response time, in milliseconds, at or under which a request
// counts as satisfying in the Apdex score. The standard leaves the choice to
// the reporter and asks that it is stated; its own default of 4 seconds was
// chosen for whole web pages, so an API states a far lower one.
const ApdexT = 100.0

// Apdex is the Apdex score of response times in milliseconds: satisfied
// requests (at most T) count in full, tolerating ones (at most 4T) half,
// failed is the number of requests with no usable answer (frustrated).
// Source: Apdex Technical Specification 1.1, apdex.org.
func Apdex(millis []float64, failed int) (float64, bool) {
	total := len(millis) + failed
	if total == 0 {
		return 0, false
	}
	var satisfied, tolerating float64
	for _, ms := range millis {
		switch {
		case ms <= ApdexT:
			satisfied++
		case ms <= 4*ApdexT:
			tolerating++
		}
	}
	return (satisfied + tolerating/2) / float64(total), true
}

// ApdexRating is the word the Apdex specification gives a score.
func ApdexRating(score float64) string {
	switch {
	case score >= 0.94:
		return "Excellent"
	case score >= 0.85:
		return "Good"
	case score >= 0.70:
		return "Fair"
	case score >= 0.50:
		return "Poor"
	default:
		return "Unacceptable"
	}
}

func (c Compared) got() string {
	if !c.Measured {
		return "not measured"
	}
	if c.HigherIsBetter {
		return fmt.Sprintf("%.3f%s", c.Got, c.Unit)
	}
	return number(c.Got) + " " + c.Unit
}
