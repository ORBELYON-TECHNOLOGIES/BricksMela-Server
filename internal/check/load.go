package check

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"bricksmela/backend/internal/loadtest"
)

// Bench is the copy of the stack the load run drives: its own database with
// test data, its own Redis, two API instances and Nginx, on a network of its
// own (deploy/check/docker-compose.bench.yml). The live server's data and
// visitors are never part of a load run.
type Bench struct {
	// Base is the bench's Nginx, e.g. http://nginx:8080/v1.
	Base string
	// Metrics are the instances' metrics pages, e.g. http://api1:6060/metrics.
	Metrics []string
	// StepSeconds is the measured length of each step of the ramp.
	StepSeconds int
	Client      *http.Client
	// ThinkMin and ThinkMax bound the pause of a user of the crowd between
	// an answer and their next request; 3 to 7 seconds when both are 0.
	ThinkMin, ThinkMax time.Duration
	// places are found once and used by every run of the stage.
	places *loadtest.Places
}

// Steps of the ramp, in requests per second. The SRS asks for 2,000 held
// and 5,000 as a peak (PERF-03); 500 is the load of the Amazon reference.
var Steps = []int{100, 250, 500, 1000, 2000, 3000, 4000, 5000}

const (
	normalRate = 500
	highRate   = 2000
	peakRate   = 5000
	// A step is answered on time when its p95 is at most this.
	onTimeMillis = 300.0
)

// Limit says where the limit was at the first step the bench did not hold,
// from how busy the whole server's processors were during it.
func Limit(rate int, busy float64) string {
	said := fmt.Sprintf("at %d requests per second the server's processors were %.0f%% busy, the load generator and the live services included: ", rate, busy)
	if busy >= 90 {
		return said + "the server had no processor left to give, so this is the ceiling of the machine with the generator on it"
	}
	return said + "the server had processor to spare, so the limit was a service's own share of it (the processor limits listed with the ramp) or a queue"
}

// stepName is the name a step's measurements are stored under.
func stepName(rate int) string {
	switch rate {
	case normalRate:
		return "normal"
	case highRate:
		return "high"
	case peakRate:
		return "peak"
	default:
		return "step" + strconv.Itoa(rate)
	}
}

// run is the outcome of one load run at a fixed rate.
type run struct {
	rate                    int
	asked, sent, dropped    int
	requests, errs, limited int
	// refused are the errors that were a 503: the server said it was full.
	// unanswered are the errors where no answer came at all.
	refused, unanswered int
	p50, p95, p99, p999 float64
	// missed are the SRS targets for the API's own time that were missed.
	missed []string
	// kinds is the number of request kinds that have such a target.
	targets int
}

func (x run) errorPct() float64 {
	if x.requests == 0 {
		return 100
	}
	return 100 * float64(x.errs) / float64(x.requests)
}

// errorsSaid is the share of errors as a finding states it, with what the
// errors were when there were any: a server that is full and says so at once
// is in better order than one that lets requests go without an answer.
func (x run) errorsSaid() string {
	said := fmt.Sprintf("%.3f%% (%d of %d)", x.errorPct(), x.errs, x.requests)
	if x.errs > 0 {
		said += fmt.Sprintf(": %d refused at once with 503, %d left without an answer, %d other server errors",
			x.refused, x.unanswered, x.errs-x.refused-x.unanswered)
	}
	return said
}

func (x run) keptPct() float64 {
	if x.asked == 0 {
		return 0
	}
	return 100 * float64(x.sent) / float64(x.asked)
}

// passed reports whether the step was answered correctly and on time.
func (x run) passed() bool {
	return x.limited == 0 && x.errorPct() < 100*loadtest.MaxErrorRate && x.keptPct() >= 99 && x.p95 <= onTimeMillis
}

// find looks up the bench's places and listings, once for the stage.
func (b *Bench) find(ctx context.Context) error {
	if b.places != nil {
		return nil
	}
	client := b.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	places, err := loadtest.Discover(ctx, client, b.Base)
	if err != nil {
		return err
	}
	b.places = places
	return nil
}

// drive runs the realistic mix of requests at a fixed arrival rate.
func (b *Bench) drive(ctx context.Context, rate int, length, warmup time.Duration, seed uint64) (run, error) {
	if err := b.find(ctx); err != nil {
		return run{}, err
	}
	rep, err := loadtest.Run(ctx, loadtest.Config{BaseURL: b.Base, Rate: rate, Duration: length, Warmup: warmup,
		Devices: 20000, SpreadNetworks: true, Client: b.Client, Seed: seed, Places: b.places})
	if err != nil {
		return run{}, err
	}
	x := run{rate: rate, asked: int(float64(rate) * length.Seconds()), sent: rep.Sent, dropped: rep.Dropped}
	var all []float64
	for _, k := range rep.Kinds {
		x.requests += k.Requests
		x.errs += k.Errors
		x.refused += k.Refused
		x.unanswered += k.Unanswered
		x.limited += k.RateLimited
		for _, d := range k.Latency {
			all = append(all, millis(d))
		}
		if limit, ok := loadtest.Targets[k.Kind]; ok && len(k.ServerTime) > 0 {
			x.targets++
			if p95 := loadtest.Percentile(k.ServerTime, 95); p95 > limit {
				x.missed = append(x.missed, fmt.Sprintf("%s %s (target %s)", k.Kind, p95.Round(10*time.Microsecond), limit))
			}
		}
	}
	x.p50, x.p95, x.p99, x.p999 = percentile(all, 50), percentile(all, 95), percentile(all, 99), percentile(all, 99.9)
	return x, nil
}

// instance is what one API instance says about itself on its metrics page.
type instance struct {
	requests   float64
	memory     float64
	goroutines float64
	uptime     float64
	ok         bool
}

func (b *Bench) scrape(ctx context.Context) []instance {
	out := make([]instance, len(b.Metrics))
	client := &http.Client{Timeout: 5 * time.Second}
	for i, u := range b.Metrics {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			continue
		}
		res, err := client.Do(req)
		if err != nil {
			continue
		}
		in := instance{ok: res.StatusCode == http.StatusOK}
		sc := bufio.NewScanner(io.LimitReader(res.Body, 8<<20))
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "#") {
				continue
			}
			name, value, found := strings.Cut(line, " ")
			v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if !found || err != nil {
				continue
			}
			switch {
			case strings.HasPrefix(name, "bm_http_requests_total{"):
				in.requests += v
			case name == "bm_go_memory_total_bytes":
				in.memory = v
			case name == "bm_go_goroutines":
				in.goroutines = v
			case name == "bm_process_uptime_seconds":
				in.uptime = v
			}
		}
		_ = res.Body.Close()
		out[i] = in
	}
	return out
}

// shares is each instance's share of the requests between two readings, in
// percent, and whether every instance could be read.
func shares(before, after []instance) ([]float64, bool) {
	out := make([]float64, len(after))
	total := 0.0
	for i := range after {
		if !before[i].ok || !after[i].ok {
			return nil, false
		}
		out[i] = max(after[i].requests-before[i].requests, 0)
		total += out[i]
	}
	if total == 0 {
		return nil, false
	}
	for i := range out {
		out[i] = 100 * out[i] / total
	}
	return out, true
}

// OpenReport reads the report a part left in dir, or starts one: the load
// run is several commands that add to one report.
func OpenReport(dir, part string) (*Report, error) {
	f, err := os.Open(filepath.Join(dir, part+".tsv")) // #nosec G304 -- the run folder the operator names
	if errors.Is(err, os.ErrNotExist) {
		return NewReport(part), nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return Parse(part, f)
}

// Ramp raises the load step by step and records what each step did. It
// stops at the first step the bench cannot keep up with: steps above it
// would only measure the queue.
func (b *Bench) Ramp(ctx context.Context, r *Report, progress io.Writer) error {
	length := time.Duration(max(b.StepSeconds, 5)) * time.Second
	capacity := 0
	stopped := 0
	explained := false
	// Each step draws its requests from a sequence of its own.
	seed := uint64(100)
	for i, rate := range Steps {
		seed++
		name := stepName(rate)
		title := fmt.Sprintf("%d requests per second", rate)
		if stopped > 0 {
			if rate == normalRate || rate == highRate || rate == peakRate {
				r.Check(Capacity, "ramp."+name, title+": answered correctly and on time", false,
					fmt.Sprintf("not reached: the bench stopped keeping up at %d", stopped), "errors under 0.1%, p95 at most 300 ms")
			}
			continue
		}
		warmup := 4 * time.Second
		if i == 0 {
			warmup = 10 * time.Second
		}
		before := b.scrape(ctx)
		idle := processor()
		x, err := b.drive(ctx, rate, length, warmup, seed)
		if err != nil {
			return err
		}
		busy, measured := Busy(idle, processor())
		after := b.scrape(ctx)
		line := fmt.Sprintf("    %5d requests/s  p50 %s  p95 %s  p99 %s  errors %.3f%%  sent %.1f%%",
			rate, ms(x.p50), ms(x.p95), ms(x.p99), x.errorPct(), x.keptPct())
		if measured {
			line += fmt.Sprintf("  server's processors %.0f%% busy", busy)
			r.Set("load."+name+".cpu_pct", busy)
		}
		fmt.Fprintln(progress, line)
		r.Set("load."+name+".rate", float64(rate))
		r.Set("load."+name+".p50_ms", x.p50)
		r.Set("load."+name+".p95_ms", x.p95)
		r.Set("load."+name+".p99_ms", x.p99)
		r.Set("load."+name+".p999_ms", x.p999)
		r.Set("load."+name+".error_pct", x.errorPct())
		if x.limited > 0 {
			r.Skipped(Capacity, "ramp."+name, title+": answered correctly and on time",
				fmt.Sprintf("%d requests were rate limited: the bench's limits were not raised", x.limited))
			continue
		}
		r.Check(Capacity, "ramp."+name+".errors", title+": server errors", x.errorPct() < 100*loadtest.MaxErrorRate, x.errorsSaid(), "under 0.1%")
		r.Grade(Capacity, "ramp."+name+".p95", title+": p95", x.p95, onTimeMillis, 2000, "ms")
		r.Check(Capacity, "ramp."+name+".sent", title+": no request waited behind a full queue", x.keptPct() >= 99,
			fmt.Sprintf("%.1f%% sent, %d dropped", x.keptPct(), x.dropped), "99% or more")
		if x.passed() {
			capacity = rate
		} else if measured && !explained {
			// The first step that is not held says where the limit is.
			explained = true
			r.Note("%s", Limit(rate, busy))
		}
		if x.errorPct() > 5 || x.keptPct() < 90 {
			stopped = rate
		}
		if rate == highRate {
			if x.p50 > 0 {
				r.Grade(Smoothness, "load.tail", title+": the slow requests (p99) against the typical one (p50)", x.p99/x.p50, 5, 50, "times")
			}
			if x.targets > 0 {
				met := x.targets - len(x.missed)
				measured := fmt.Sprintf("%d of %d", met, x.targets)
				if len(x.missed) > 0 {
					measured += ": missed " + strings.Join(x.missed, "; ")
				}
				r.Share(Capacity, "ramp.srs", title+": the SRS targets for time inside the API (section 22)", met, x.targets, measured, "every target")
			}
			if share, ok := shares(before, after); ok && len(share) > 1 {
				busiest := 0.0
				for _, s := range share {
					busiest = max(busiest, s)
				}
				even := 100 / float64(len(share))
				r.Set("load.balance.max_share_pct", busiest)
				r.Grade(Balance, "share", title+": the busier instance's share of the work", busiest, even+5, even+25, "%")
			} else {
				r.Skipped(Balance, "share", title+": the busier instance's share of the work", "the instances' request counts could not be read")
			}
		}
	}
	r.Set("load.capacity_rps", float64(capacity))
	r.GradeHigh(Capacity, "capacity", "Highest step answered correctly and on time", float64(capacity), highRate, float64(Steps[0]), "requests/s")
	r.Note("the load generator ran on the same server as the bench and took part of its processor, so these figures are a lower bound")
	return nil
}

func ms(v float64) string { return number(v) + " ms" }

// Soak holds a steady load and looks for what only time shows: errors that
// build up, speed that drifts, memory and goroutines that grow, an instance
// that restarts.
func (b *Bench) Soak(ctx context.Context, r *Report, rate, seconds int, progress io.Writer) error {
	third := time.Duration(max(seconds/3, 5)) * time.Second
	before := b.scrape(ctx)
	var parts []run
	for i := range 3 {
		x, err := b.drive(ctx, rate, third, 3*time.Second, uint64(1000+i))
		if err != nil {
			return err
		}
		fmt.Fprintf(progress, "    part %d of 3  p50 %s  p95 %s  errors %.3f%%\n", i+1, ms(x.p50), ms(x.p95), x.errorPct())
		parts = append(parts, x)
	}
	// Idle connections close and the collector runs before the reading.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(8 * time.Second):
	}
	after := b.scrape(ctx)
	title := fmt.Sprintf("Soak at %d requests per second for %d s", rate, 3*int(third.Seconds()))
	r.Set("load.soak.seconds", 3*third.Seconds())
	r.Set("load.soak.rate", float64(rate))
	requests, errs, limited := 0, 0, 0
	for _, x := range parts {
		requests, errs, limited = requests+x.requests, errs+x.errs, limited+x.limited
	}
	if limited > 0 || requests == 0 {
		r.Skipped(Stability, "soak.errors", title+": server errors", fmt.Sprintf("%d requests were rate limited", limited))
		return nil
	}
	pct := 100 * float64(errs) / float64(requests)
	r.Check(Stability, "soak.errors", title+": server errors", pct < 100*loadtest.MaxErrorRate, fmt.Sprintf("%.3f%% (%d of %d)", pct, errs, requests), "under 0.1%")
	first, last := parts[0].p95, parts[2].p95
	drift := 0.0
	// A difference under 5 ms is noise, whatever its percentage.
	if first > 0 && last-first > 5 {
		drift = 100 * (last - first) / first
	}
	r.Set("load.soak.drift_pct", drift)
	r.Grade(Stability, "soak.drift", title+": p95 at the end against the start", drift, 20, 200, "% slower")
	var memBefore, memAfter, goBefore, goAfter float64
	readable, restarted := true, 0
	for i := range after {
		readable = readable && before[i].ok && after[i].ok
		memBefore, memAfter = memBefore+before[i].memory, memAfter+after[i].memory
		goBefore, goAfter = goBefore+before[i].goroutines, goAfter+after[i].goroutines
		if after[i].uptime < before[i].uptime {
			restarted++
		}
	}
	// An instance whose metrics could be read before the soak and not after
	// it has stopped: with no restart policy in the bench it does not come
	// back, so its uptime can never show the restart.
	if gone := vanished(before, after); gone > 0 {
		r.Check(Stability, "soak.restarts", title+": no instance restarted", false,
			fmt.Sprintf("%d instance(s) stopped answering during the soak", gone), "none")
		return nil
	}
	if !readable || memBefore == 0 || len(after) == 0 {
		r.Skipped(Stability, "soak.memory", title+": memory of the API", "the instances' metrics could not be read")
		return nil
	}
	growth := max(100*(memAfter-memBefore)/memBefore, 0)
	r.Set("load.soak.memory_growth_pct", growth)
	r.Grade(Stability, "soak.memory", title+": memory of the API grew by", growth, 20, 150, "%")
	routines := 0.0
	if goBefore > 0 {
		routines = max(100*(goAfter-goBefore)/goBefore, 0)
	}
	r.Grade(Stability, "soak.goroutines", title+": goroutines left over grew by", routines, 25, 300, "%")
	r.Check(Stability, "soak.restarts", title+": no instance restarted", restarted == 0, strconv.Itoa(restarted), "none")
	return nil
}

// vanished counts the instances whose metrics could be read before a stage
// and could not be read after it.
func vanished(before, after []instance) int {
	gone := 0
	for i := range after {
		if i < len(before) && before[i].ok && !after[i].ok {
			gone++
		}
	}
	return gone
}

// recoveryWindows is how many short runs are made after the spike, at most,
// while waiting for the server to be itself again. Each takes 3 seconds, so
// the recovery time is known to 3 seconds.
const recoveryWindows = 13

// Spike jumps from a quiet server straight to a high rate, with no ramp and
// no warm-up, and then watches the server come back.
//
// The rate may be above what the server can hold; that is the point. A
// server in good order answers what it can, refuses the rest at once (503
// with Retry-After) instead of letting requests wait, keeps running, and is
// as fast as before within seconds of the spike ending. So the spike is not
// graded by how many requests were answered, but by how many were left
// without any answer, by how long the answered ones took, and by the
// recovery.
func (b *Bench) Spike(ctx context.Context, r *Report, rate, seconds int, progress io.Writer) error {
	quiet := 50
	if rate < 4*quiet {
		quiet = max(rate/4, 1)
	}
	before, err := b.drive(ctx, quiet, 8*time.Second, 2*time.Second, 4000)
	if err != nil {
		return err
	}
	up := b.scrape(ctx)
	spike, err := b.drive(ctx, rate, time.Duration(seconds)*time.Second, 0, 4001)
	if err != nil {
		return err
	}
	// Fast again means the p95 of the quiet server, with room for noise.
	limit := max(2*before.p95, before.p95+25)
	began := time.Now()
	recovered := -1.0
	var after run
	for i := range recoveryWindows {
		if after, err = b.drive(ctx, quiet, 2*time.Second, time.Second, uint64(4100+i)); err != nil {
			return err
		}
		if after.limited == 0 && after.errs == 0 && after.keptPct() >= 99 && after.p95 <= limit {
			recovered = time.Since(began).Seconds()
			break
		}
	}
	down := b.scrape(ctx)

	title := fmt.Sprintf("Spike from %d to %d requests per second for %d s", quiet, rate, seconds)
	if spike.limited > 0 {
		r.Skipped(Stability, "spike", title, fmt.Sprintf("%d requests were rate limited", spike.limited))
		return nil
	}
	asked := max(spike.asked, 1)
	answered := spike.requests - spike.errs
	unanswered := max(asked-answered-spike.refused, 0)
	pct := func(n int) float64 { return 100 * float64(n) / float64(asked) }
	fmt.Fprintf(progress, "    spike  answered %.1f%%  refused at once %.1f%%  left without an answer %.1f%%  p95 %s\n",
		pct(answered), pct(spike.refused), pct(unanswered), ms(spike.p95))
	r.Set("load.spike.rate", float64(rate))
	r.Set("load.spike.served_pct", pct(answered))
	r.Set("load.spike.refused_pct", pct(spike.refused))
	r.Set("load.spike.unanswered_pct", pct(unanswered))
	r.Set("load.spike.p95_ms", spike.p95)
	r.Grade(Stability, "spike.unanswered", title+": requests left without an answer", pct(unanswered), 1, 25, "%")
	if answered == 0 {
		r.Check(Smoothness, "spike.p95", title+": p95 of the requests answered", false, "no request was answered", "an answer")
	} else {
		r.Grade(Smoothness, "spike.p95", title+": p95 of the requests answered", spike.p95, onTimeMillis, 3000, "ms")
	}
	readable, restarted := len(up) > 0 && len(up) == len(down), 0
	for i := range down {
		if !readable {
			break
		}
		readable = up[i].ok && down[i].ok
		if down[i].uptime < up[i].uptime {
			restarted++
		}
	}
	if gone := vanished(up, down); gone > 0 {
		r.Check(Stability, "spike.restarts", title+": no instance restarted", false,
			fmt.Sprintf("%d instance(s) stopped answering during the spike", gone), "none")
	} else if readable {
		r.Check(Stability, "spike.restarts", title+": no instance restarted", restarted == 0, strconv.Itoa(restarted), "none")
	} else {
		r.Skipped(Stability, "spike.restarts", title+": no instance restarted", "the instances' metrics could not be read")
	}
	if recovered < 0 {
		fmt.Fprintf(progress, "    after the spike  not fast and correct again within %d runs: p95 %s against %s before, %d errors\n",
			recoveryWindows, ms(after.p95), ms(before.p95), after.errs)
		r.Check(Stability, "recovery", "After the spike: answers are fast and correct again", false,
			fmt.Sprintf("not within %d s: p95 %s against %s before, %d errors in the last run", int(time.Since(began).Seconds()), ms(after.p95), ms(before.p95), after.errs),
			"within 40 s")
		return nil
	}
	fmt.Fprintf(progress, "    after the spike  fast and correct again in %.0f s: p95 %s against %s before\n", recovered, ms(after.p95), ms(before.p95))
	r.Set("load.recovery.seconds", recovered)
	r.Grade(Stability, "recovery", "After the spike: seconds until answers are fast and correct again", recovered, 10, 40, "s")
	return nil
}

// crowdTargetMillis is the p95 a crowd's requests are to stay under.
const crowdTargetMillis = 50.0

// Crowd holds users online at the same time, each on a connection of their
// own, asking, reading the answer for a few seconds and asking again. The
// other stages send requests at a rate from a pool of connections; this one
// shows what the server does with thousands of open connections and the
// requests of as many people.
func (b *Bench) Crowd(ctx context.Context, r *Report, users, seconds int, progress io.Writer) error {
	if err := b.find(ctx); err != nil {
		return err
	}
	low, high := b.ThinkMin, b.ThinkMax
	if low == 0 && high == 0 {
		low, high = 3*time.Second, 7*time.Second
	}
	// The users come online at 500 a second: the stage measures a crowd
	// that is there, not its arrival.
	arrive := max(time.Duration(users)*time.Second/500, 2*time.Second)
	up := b.scrape(ctx)
	rep, err := loadtest.Crowd(ctx, loadtest.CrowdConfig{BaseURL: b.Base, Users: users, Arrive: arrive,
		Duration: time.Duration(seconds) * time.Second, ThinkMin: low, ThinkMax: high, Seed: 5000, Places: b.places})
	if err != nil {
		return err
	}
	down := b.scrape(ctx)
	x := run{}
	var all []float64
	for _, k := range rep.Kinds {
		x.requests += k.Requests
		x.errs += k.Errors
		x.refused += k.Refused
		x.unanswered += k.Unanswered
		x.limited += k.RateLimited
		for _, d := range k.Latency {
			all = append(all, millis(d))
		}
	}
	x.p50, x.p95, x.p99 = percentile(all, 50), percentile(all, 95), percentile(all, 99)
	perSecond := float64(x.requests) / float64(max(seconds, 1))
	title := fmt.Sprintf("%d users online at once for %d s", users, seconds)
	fmt.Fprintf(progress, "    %d users, each asking every %s to %s: %.0f requests/s  p50 %s  p95 %s  p99 %s  errors %.3f%%  users without any answer %d\n",
		users, low, high, perSecond, ms(x.p50), ms(x.p95), ms(x.p99), x.errorPct(), rep.Silent)
	r.Set("load.crowd.users", float64(users))
	r.Set("load.crowd.rate", perSecond)
	r.Set("load.crowd.p50_ms", x.p50)
	r.Set("load.crowd.p95_ms", x.p95)
	r.Set("load.crowd.p99_ms", x.p99)
	r.Set("load.crowd.error_pct", x.errorPct())
	if x.limited > 0 {
		r.Skipped(Capacity, "crowd", title, fmt.Sprintf("%d requests were rate limited: the bench's limits were not raised", x.limited))
		return nil
	}
	if x.requests == 0 {
		r.Check(Capacity, "crowd.errors", title+": server errors", false, "no request was made", "under 0.1%")
		return nil
	}
	r.Check(Capacity, "crowd.errors", title+": server errors", x.errorPct() < 100*loadtest.MaxErrorRate, x.errorsSaid(), "under 0.1%")
	if len(all) == 0 {
		r.Check(Capacity, "crowd.p95", title+": p95", false, "no request was answered", "an answer")
	} else {
		r.Grade(Capacity, "crowd.p95", title+": p95", x.p95, crowdTargetMillis, 500, "ms")
	}
	r.Check(Stability, "crowd.silent", title+": no user was left without any answer", rep.Silent == 0,
		fmt.Sprintf("%d of %d users", rep.Silent, users), "none")
	readable, restarted := len(up) > 0 && len(up) == len(down), 0
	for i := range down {
		if !readable {
			break
		}
		readable = up[i].ok && down[i].ok
		if down[i].uptime < up[i].uptime {
			restarted++
		}
	}
	switch gone := vanished(up, down); {
	case gone > 0:
		r.Check(Stability, "crowd.restarts", title+": no instance restarted", false,
			fmt.Sprintf("%d instance(s) stopped answering under the crowd", gone), "none")
	case readable:
		r.Check(Stability, "crowd.restarts", title+": no instance restarted", restarted == 0, strconv.Itoa(restarted), "none")
	default:
		r.Skipped(Stability, "crowd.restarts", title+": no instance restarted", "the instances' metrics could not be read")
	}
	return nil
}

// Failover drives a steady load while the script that started it kills one
// API instance and brings it back. What counts is how many requests the
// visitors lost.
func (b *Bench) Failover(ctx context.Context, r *Report, rate, seconds int, progress io.Writer) error {
	x, err := b.drive(ctx, rate, time.Duration(seconds)*time.Second, 3*time.Second, 2000)
	if err != nil {
		return err
	}
	fmt.Fprintf(progress, "    one instance killed and restarted  p95 %s  errors %.3f%% (%d of %d)\n", ms(x.p95), x.errorPct(), x.errs, x.requests)
	title := fmt.Sprintf("One of two instances killed at %d requests per second", rate)
	r.Set("load.failover.error_pct", x.errorPct())
	r.Set("load.failover.p95_ms", x.p95)
	r.Grade(Balance, "failover.errors", title+": requests lost", x.errorPct(), 0.1, 5, "%")
	r.Grade(Balance, "failover.p95", title+": p95", x.p95, onTimeMillis, 3000, "ms")
	return nil
}

// Recovered checks that every instance takes work again after the failover.
func (b *Bench) Recovered(ctx context.Context, r *Report, rate int, progress io.Writer) error {
	before := b.scrape(ctx)
	x, err := b.drive(ctx, rate, 10*time.Second, 3*time.Second, 3000)
	if err != nil {
		return err
	}
	share, ok := shares(before, b.scrape(ctx))
	title := "After the restart, every instance takes work again"
	if !ok {
		r.Check(Balance, "failover.recovered", title, false, "an instance's metrics could not be read", "every instance answers")
		return nil
	}
	least := 100.0
	for _, s := range share {
		least = min(least, s)
	}
	fmt.Fprintf(progress, "    after the restart  least busy instance %.0f%%  errors %.3f%%\n", least, x.errorPct())
	r.Check(Balance, "failover.recovered", title, least >= 25 && x.errorPct() < 100*loadtest.MaxErrorRate,
		fmt.Sprintf("least busy instance %.0f%%, errors %.3f%%", least, x.errorPct()), "25% or more each, errors under 0.1%")
	return nil
}

// Limiter asks for one listing over and over from one install on one
// network address. The scraping limit must slow it down, and the server
// must not fail while it does.
func (b *Bench) Limiter(ctx context.Context, r *Report, progress io.Writer) error {
	client := b.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	// The listing comes from the search every other stage uses. The public
	// sitemap is no source for it: the worker writes that, and the bench
	// runs none.
	if err := b.find(ctx); err != nil {
		return err
	}
	listing := b.places.Listing()
	if listing == "" {
		return errors.New("check: the bench shows no listing; was it seeded?")
	}
	const total = 3000
	var limited, failed, served atomic.Int64
	var wg sync.WaitGroup
	jobs := make(chan struct{})
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range jobs {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.Base+"/listings/"+listing, nil)
				if err != nil {
					failed.Add(1)
					continue
				}
				req.Header.Set("X-Device-Id", "c0ffee00c0ffee00c0ffee00c0ffee04")
				req.Header.Set("CF-Connecting-IP", "10.250.250.250")
				res, err := client.Do(req)
				if err != nil {
					failed.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, res.Body)
				_ = res.Body.Close()
				switch {
				case res.StatusCode == http.StatusTooManyRequests:
					limited.Add(1)
				case res.StatusCode >= 500:
					failed.Add(1)
				default:
					served.Add(1)
				}
			}
		}()
	}
	for range total {
		jobs <- struct{}{}
	}
	close(jobs)
	wg.Wait()
	fmt.Fprintf(progress, "    one install, %d requests  served %d  slowed down %d  failed %d\n", total, served.Load(), limited.Load(), failed.Load())
	r.Check(Security, "limiter", fmt.Sprintf("One install asking %d times in a row is slowed down", total), limited.Load() > 0,
		fmt.Sprintf("%d served, %d answered 429", served.Load(), limited.Load()), "429 once the limit is reached")
	r.Check(Security, "limiter.errors", "The server does not fail while it slows a client down", failed.Load() == 0,
		fmt.Sprintf("%d failed", failed.Load()), "none")
	return nil
}
