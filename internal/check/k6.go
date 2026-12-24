package check

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"bricksmela/backend/internal/loadtest"
)

// k6Run is what k6 measured in its run (deploy/check/k6-mix.js). The script
// counts the measured phase in metrics of its own, so the warm-up and the
// requests that find the places are in none of these numbers.
type k6Run struct {
	requests, errs, refused, limited int
	p50, p95, p99                    float64
}

// readK6 reads the summary k6 wrote at the end of its run.
func readK6(in io.Reader) (k6Run, error) {
	var doc struct {
		Metrics map[string]struct {
			Values map[string]float64 `json:"values"`
		} `json:"metrics"`
	}
	if err := json.NewDecoder(io.LimitReader(in, 64<<20)).Decode(&doc); err != nil {
		return k6Run{}, fmt.Errorf("the k6 summary cannot be read: %w", err)
	}
	// A counter that was never added to is not in the summary: that is zero.
	count := func(name string) int { return int(doc.Metrics[name].Values["count"]) }
	x := k6Run{requests: count("measured_requests"), errs: count("measured_errors"),
		refused: count("measured_refused"), limited: count("measured_limited")}
	if x.requests == 0 {
		return k6Run{}, errors.New("the k6 summary holds no measured request")
	}
	times := doc.Metrics["measured_duration"].Values
	x.p50, x.p95, x.p99 = times["med"], times["p(95)"], times["p(99)"]
	if x.requests > x.errs+x.limited && x.p95 == 0 {
		return k6Run{}, errors.New("the k6 summary holds no response times")
	}
	return x, nil
}

// agree reports whether two tools tell the same story about the response
// times of one server at one rate. The typical request (p50) must be within
// 10 ms, or the smaller at least half of the larger. The slow requests
// (p95) are held to a wide bound only, 100 ms or a fifth of the larger: the
// two runs are made one after the other, a p95 over half a minute moves with
// a single slow moment of the server, and the tools measure differently (k6
// from the moment a request is sent, the built-in generator from the moment
// it was due). The check is there to catch a tool that tells another story,
// not noise.
func agree(p50a, p50b, p95a, p95b float64) bool {
	typical := math.Abs(p50a-p50b) <= max(10, max(p50a, p50b)/2)
	slow := math.Abs(p95a-p95b) <= max(100, 4*max(p95a, p95b)/5)
	return typical && slow
}

// K6 grades the run k6 made at this rate and then drives the built-in
// generator at the same rate for comparison. Two tools that share no code
// and tell the same story are worth more than either alone; when they
// disagree, neither is taken for right and the finding asks for a look.
func (b *Bench) K6(ctx context.Context, r *Report, summary io.Reader, rate, seconds int, progress io.Writer) error {
	title := fmt.Sprintf("k6 at %d requests per second for %d s", rate, seconds)
	x, err := readK6(summary)
	if err != nil {
		r.Check(Capacity, "k6", title, false, err.Error(), "a complete run")
		return nil
	}
	fmt.Fprintf(progress, "    k6  p50 %s  p95 %s  p99 %s  errors %d of %d\n", ms(x.p50), ms(x.p95), ms(x.p99), x.errs, x.requests)
	if x.limited > 0 {
		r.Skipped(Capacity, "k6", title, fmt.Sprintf("%d requests were rate limited", x.limited))
		return nil
	}
	errorPct := 100 * float64(x.errs) / float64(x.requests)
	keptPct := 100 * float64(x.requests) / float64(max(rate*seconds, 1))
	r.Set("load.k6.rate", float64(rate))
	r.Set("load.k6.p50_ms", x.p50)
	r.Set("load.k6.p95_ms", x.p95)
	r.Set("load.k6.p99_ms", x.p99)
	r.Set("load.k6.error_pct", errorPct)
	r.Check(Capacity, "k6.errors", title+": server errors", errorPct < 100*loadtest.MaxErrorRate,
		fmt.Sprintf("%.3f%% (%d of %d)", errorPct, x.errs, x.requests), "under 0.1%")
	r.Grade(Capacity, "k6.p95", title+": p95", x.p95, onTimeMillis, 2000, "ms")
	r.Check(Capacity, "k6.sent", title+": every request was sent on time", keptPct >= 99,
		fmt.Sprintf("%.1f%% of %d", min(keptPct, 100), rate*seconds), "99% or more")

	ref, err := b.drive(ctx, rate, time.Duration(min(max(seconds, 5), 20))*time.Second, 3*time.Second, 5000)
	if err != nil {
		return err
	}
	fmt.Fprintf(progress, "    built-in generator at the same rate  p50 %s  p95 %s  errors %.3f%%\n", ms(ref.p50), ms(ref.p95), ref.errorPct())
	r.Set("load.k6.reference_p95_ms", ref.p95)
	compare := "The two load tools agree at " + fmt.Sprintf("%d", rate) + " requests per second"
	measured := fmt.Sprintf("k6 p50 %s, p95 %s and errors %.3f%%; built-in generator p50 %s, p95 %s and errors %.3f%%",
		ms(x.p50), ms(x.p95), errorPct, ms(ref.p50), ms(ref.p95), ref.errorPct())
	limit := 100 * loadtest.MaxErrorRate
	if agree(x.p50, ref.p50, x.p95, ref.p95) && (errorPct < limit) == (ref.errorPct() < limit) {
		r.Check(Capacity, "k6.agreement", compare, true, measured, "")
	} else {
		r.Warned(Capacity, "k6.agreement", compare, measured, "the same story from both")
	}
	return nil
}
