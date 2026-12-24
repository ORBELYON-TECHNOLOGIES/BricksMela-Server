package check_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/check"
	"bricksmela/backend/internal/loadtest"
	"bricksmela/backend/internal/platform/settings"
)

func find(t *testing.T, r *check.Report, id string) check.Result {
	t.Helper()
	for _, res := range r.Results {
		if res.ID == id {
			return res
		}
	}
	t.Fatalf("no result %q in the %s report", id, r.Part)
	return check.Result{}
}

func TestGrading(t *testing.T) {
	r := check.NewReport("speed")
	cases := []struct {
		value  float64
		points float64
		status check.Status
	}{{50, 1, check.Pass}, {100, 1, check.Pass}, {450, 0.5, check.Warn}, {800, 0, check.Fail}, {5000, 0, check.Fail}}
	for _, c := range cases {
		res := r.Grade(check.Speed, "x", "x", c.value, 100, 800, "ms")
		if math.Abs(res.Points-c.points) > 1e-9 || res.Status != c.status {
			t.Errorf("Grade(%v) = %v %s, want %v %s", c.value, res.Points, res.Status, c.points, c.status)
		}
	}
	if res := r.GradeHigh(check.Speed, "y", "y", 0.72, 0.94, 0.5, ""); math.Abs(res.Points-0.5) > 1e-9 || res.Status != check.Warn {
		t.Errorf("GradeHigh in the middle = %v %s", res.Points, res.Status)
	}
	if res := r.Share(check.Correctness, "z", "z", 0, 0, "", ""); res.Status != check.Skip {
		t.Errorf("a share of nothing is %s, want skip", res.Status)
	}
}

func TestReportFile(t *testing.T) {
	r := check.NewReport("health")
	r.Check(check.Health, "disk", "Disk\thas room\n", true, "10% used", "under 80%")
	r.Warned(check.Health, "updates", "Updates", "3 pending", "none")
	r.Skipped(check.Health, "heartbeat", "Outside heartbeat", "not set up")
	r.Set("health.disk_used_pct", 10.5)
	r.Note("a remark")
	var b bytes.Buffer
	if _, err := r.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	back, err := check.Parse("health", &b)
	if err != nil {
		t.Fatal(err)
	}
	if len(back.Results) != 3 || back.Results[0].Title != "Disk has room" || back.Values["health.disk_used_pct"] != 10.5 || len(back.Notes) != 1 {
		t.Fatalf("read back %+v", back)
	}
	for _, bad := range []string{"R\thealth\tx\tgreat\t1\t1\ta\tb\tc", "R\thealth\tx\tpass\t2\t1\ta\tb\tc", "R\ttoo\tfew", "V\tname\tmany", "what is this"} {
		if _, err := check.Parse("health", strings.NewReader(bad+"\n")); err == nil {
			t.Errorf("line %q was accepted", bad)
		}
	}
}

func full(t *testing.T) []*check.Report {
	t.Helper()
	var reports []*check.Report
	for _, c := range check.Categories {
		r := check.NewReport("code")
		r.Check(c.Name, "a", "a", true, "", "")
		reports = append(reports, r)
	}
	return reports
}

func TestVerdicts(t *testing.T) {
	if s := check.Compute(nil); s.Verdict != check.Incomplete || s.Covered != 0 {
		t.Errorf("nothing measured: %s, covered %v", s.Verdict, s.Covered)
	}
	if s := check.Compute(full(t)); s.Verdict != check.Certified || s.Overall != 100 || s.Grade != "A+" || s.Covered != 100 {
		t.Errorf("all passed: %s %v %s", s.Verdict, s.Overall, s.Grade)
	}
	// One area left out: never certified, whatever the score.
	if s := check.Compute(full(t)[1:]); s.Verdict != check.Incomplete || s.Overall != 100 {
		t.Errorf("one area missing: %s %v", s.Verdict, s.Overall)
	}
	// A warning keeps the certificate and adds a remark.
	withWarning := full(t)
	withWarning[0].Warned(check.Health, "w", "w", "", "")
	if s := check.Compute(withWarning); s.Verdict != check.CertifiedWithRemarks || len(s.Warned) != 1 {
		t.Errorf("one warning: %s", s.Verdict)
	}
	// One failed check among many passes: not certified, though the score is high.
	withFailure := full(t)
	for range 50 {
		withFailure[0].Check(check.Security, "p", "p", true, "", "")
	}
	withFailure[0].Check(check.Security, "f", "f", false, "", "")
	if s := check.Compute(withFailure); s.Verdict != check.NotCertified || s.Overall < 99 || len(s.Failed) != 1 {
		t.Errorf("one failure: %s %v", s.Verdict, s.Overall)
	}
	// A skipped check neither earns nor costs.
	withSkip := full(t)
	withSkip[0].Skipped(check.Speed, "s", "s", "nothing to measure")
	if s := check.Compute(withSkip); s.Overall != 100 || len(s.Skipped) != 1 {
		t.Errorf("one skip: %v", s.Overall)
	}
	// An area with only skipped checks was not measured.
	onlySkip := full(t)[1:]
	onlySkip[0].Skipped(check.Categories[0].Name, "s", "s", "could not run")
	if s := check.Compute(onlySkip); s.Verdict != check.Incomplete {
		t.Errorf("an area of skips only: %s", s.Verdict)
	}
	// Weights: half of the health checks failing costs half of health's 10.
	weighted := full(t)
	weighted[0].Check(check.Health, "f", "f", false, "", "")
	if s := check.Compute(weighted); math.Abs(s.Overall-95) > 1e-9 {
		t.Errorf("half of health failed: %v, want 95", s.Overall)
	}
}

func TestComparison(t *testing.T) {
	values := map[string]float64{"speed.server.p95_ms": 25, "speed.edge.p95_ms": 200, "health.availability_pct": 99.8}
	met, measured, mean, ok := check.Closeness(check.Compare(values))
	if !ok || measured != 6 || met != 2 {
		t.Fatalf("met %d of %d (ok %v)", met, measured, ok)
	}
	for _, c := range check.Compare(values) {
		switch {
		case c.Value == "speed.edge.p95_ms" && math.Abs(c.Closeness-50) > 1e-9:
			t.Errorf("200 ms against 100 ms: closeness %v, want 50", c.Closeness)
		case c.Value == "health.availability_pct" && c.Limit == 99.9 && math.Abs(c.Closeness-50) > 1e-6:
			t.Errorf("99.8%% against 99.9%%: closeness %v, want 50", c.Closeness)
		case c.Value == "load.high.p999_ms" && c.Measured:
			t.Error("a value that was not measured is compared")
		}
	}
	if mean <= 0 || mean >= 100 {
		t.Errorf("mean closeness %v", mean)
	}
	if _, _, _, ok := check.Closeness(check.Compare(nil)); ok {
		t.Error("nothing measured, and still a closeness")
	}
	if a, ok := check.Apdex([]float64{10, 50, 100, 250, 400, 900}, 2); !ok || math.Abs(a-(3+1)/8.0) > 1e-9 {
		t.Errorf("apdex %v", a)
	}
	if _, ok := check.Apdex(nil, 0); ok {
		t.Error("apdex of nothing")
	}
}

// The slow requests at rest are judged in milliseconds: a fast server is not
// marked down for the ratio to its own typical request.
func TestRestTail(t *testing.T) {
	cases := []struct {
		p50, p99 float64
		status   check.Status
	}{{15, 70, check.Pass}, {15, 100, check.Pass}, {12, 223, check.Warn}, {40, 600, check.Warn}, {20, 1000, check.Fail}}
	for _, c := range cases {
		r := check.NewReport("speed")
		check.RestTail(r, c.p50, c.p99)
		if got := find(t, r, "rest.tail").Status; got != c.status {
			t.Errorf("p50 %v, p99 %v: %s, want %s", c.p50, c.p99, got, c.status)
		}
	}
	r := check.NewReport("speed")
	check.RestTail(r, 0, 0)
	if len(r.Results) != 0 {
		t.Error("nothing was timed, and still a finding")
	}
}

// The kernel's counters say how many packets had to be sent again.
func TestPathLoss(t *testing.T) {
	const page = "Ip: Forwarding DefaultTTL\nIp: 1 64\nTcp: RtoAlgorithm RtoMin RtoMax MaxConn ActiveOpens PassiveOpens AttemptFails EstabResets CurrEstab InSegs OutSegs RetransSegs InErrs OutRsts InCsumErrors\nTcp: 1 200 120000 -1 10 5 0 0 2 %d %d %d 0 0 0\nUdp: InDatagrams\nUdp: 4\n"
	before := check.ParseSegments(fmt.Sprintf(page, 1000, 1000, 10))
	cases := []struct {
		sent, again int
		status      check.Status
		found       bool
	}{{6000, 10, check.Pass, true}, {6000, 29, check.Warn, true}, {6000, 400, check.Fail, true}, {1100, 60, "", false}}
	for _, c := range cases {
		r := check.NewReport("speed")
		check.PathLoss(r, before, check.ParseSegments(fmt.Sprintf(page, c.sent, c.sent, c.again)))
		if !c.found {
			if len(r.Results) != 0 {
				t.Errorf("%d packets are too few to say, and still a finding", c.sent-1000)
			}
			continue
		}
		if got := find(t, r, "network.resent").Status; got != c.status {
			t.Errorf("%d of %d sent again: %s, want %s", c.again-10, c.sent-1000, got, c.status)
		}
	}
	r := check.NewReport("speed")
	check.PathLoss(r, check.ParseSegments("no counters here"), check.ParseSegments(fmt.Sprintf(page, 9000, 9000, 900)))
	if len(r.Results) != 0 {
		t.Error("no counters before, and still a finding")
	}
}

func TestTestsSummary(t *testing.T) {
	stream := `{"Action":"run","Package":"bricksmela/backend/internal/a","Test":"TestOne"}
{"Action":"pass","Package":"bricksmela/backend/internal/a","Test":"TestOne"}
{"Action":"skip","Package":"bricksmela/backend/internal/a","Test":"TestTwo"}
{"Action":"pass","Package":"bricksmela/backend/internal/a"}
{"Action":"fail","Package":"bricksmela/backend/internal/b","Test":"TestThree"}
{"Action":"fail","Package":"bricksmela/backend/internal/b"}
not json at all
{"Action":"skip","Package":"bricksmela/backend/cmd/api"}
`
	r := check.NewReport("code")
	if err := check.Tests(r, strings.NewReader(stream), 1); err != nil {
		t.Fatal(err)
	}
	// The failures explain the exit code: the run reached its end.
	for _, res := range r.Results {
		if res.ID == "tests.completed" {
			t.Errorf("a run with failed tests was taken for one that stopped early: %+v", res)
		}
	}
	if res := find(t, r, "tests"); res.Status != check.Fail || res.Points != 0.5 || res.Weight != 10 || !strings.Contains(res.Measured, "internal/b TestThree") {
		t.Errorf("tests: %+v", res)
	}
	if res := find(t, r, "packages"); res.Status != check.Fail || !strings.Contains(res.Measured, "internal/b") {
		t.Errorf("packages: %+v", res)
	}
	empty := check.NewReport("code")
	_ = check.Tests(empty, strings.NewReader(""), 0)
	if res := find(t, empty, "tests"); res.Status != check.Fail {
		t.Errorf("a run without a test is %s, want fail", res.Status)
	}

	// A run that was stopped half way: only passed tests in the stream, and
	// an exit code that says it did not end well. That is not a pass.
	passes := `{"Action":"pass","Package":"bricksmela/backend/internal/a","Test":"TestOne"}
{"Action":"pass","Package":"bricksmela/backend/internal/a"}
`
	cut := check.NewReport("code")
	if err := check.Tests(cut, strings.NewReader(passes), 137); err != nil {
		t.Fatal(err)
	}
	if res := find(t, cut, "tests.completed"); res.Status != check.Fail || res.Weight != 10 {
		t.Errorf("a test run that was killed: %+v", res)
	}
	whole := check.NewReport("code")
	if err := check.Tests(whole, strings.NewReader(passes), 0); err != nil {
		t.Fatal(err)
	}
	if whole.Failed() != 0 {
		t.Errorf("a complete run of passed tests failed: %+v", whole.Results)
	}
}

// TestParseRejectsUnknownArea: a finding in an area the certificate does
// not score would vanish from it, so the file is refused.
func TestParseRejectsUnknownArea(t *testing.T) {
	line := "R\tperformance\tx\tfail\t0\t1\tbad\tgood\tA check\n"
	if _, err := check.Parse("speed", strings.NewReader(line)); err == nil {
		t.Error("a result in an unknown area was accepted")
	}
	line = "R\tspeed\tx\tfail\t0\t1\tbad\tgood\tA check\n"
	if _, err := check.Parse("speed", strings.NewReader(line)); err != nil {
		t.Errorf("a result in a known area was refused: %v", err)
	}
}

// TestLivePartsDoNotPassOnNothing: a server that answers its health check
// and nothing else, or that turns every request away, must not score as if
// it had been checked.
func TestLivePartsDoNotPassOnNothing(t *testing.T) {
	ctx := context.Background()
	only := func(status int, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}

	broken := only(http.StatusInternalServerError, `{"error":{"code":"INTERNAL","message":"x","requestId":"r"}}`)
	defer broken.Close()
	speed := (&check.Live{Public: broken.URL, Samples: 3}).Speed(ctx)
	if res := find(t, speed, "edge.all"); res.Status != check.Fail {
		t.Errorf("speed of a server that answers nothing: %s %s", res.Status, res.Measured)
	}
	if speed.Failed() == 0 {
		t.Error("the speed part passed without timing anything")
	}

	limited := only(http.StatusTooManyRequests, `{"error":{"code":"RATE_LIMITED","message":"x","requestId":"r"}}`)
	defer limited.Close()
	features := (&check.Live{Public: limited.URL}).Features(ctx)
	if res := find(t, features, "limited"); res.Status != check.Fail {
		t.Errorf("features of a server that rate limits everything: %s", res.Status)
	}
	if features.Failed() == 0 {
		t.Error("the features part passed on a server that answered nothing but 429")
	}
	security := (&check.Live{Public: limited.URL}).Security(ctx)
	if res := find(t, security, "limited"); res.Status != check.Fail {
		t.Errorf("security of a server that rate limits everything: %s", res.Status)
	}
	if res := find(t, security, "hidden"); res.Status == check.Pass {
		t.Error("paths the rate limit stopped were counted as hidden")
	}
}

func TestCertificate(t *testing.T) {
	dir := t.TempDir()
	reports := full(t)
	merged := check.NewReport("speed")
	for _, r := range reports {
		merged.Results = append(merged.Results, r.Results...)
	}
	merged.Check(check.Security, "tls", "Old | TLS refused", false, "accepted", "refused")
	merged.Set("speed.edge.p95_ms", 80)
	merged.Set("speed.apdex", 0.97)
	if err := merged.Save(dir); err != nil {
		t.Fatal(err)
	}
	info := check.Info{Server: "test-server", Version: "1.0.0", Commit: "abc", RunID: "run", Profile: "quick", At: time.Unix(0, 0)}
	c, err := check.Build(dir, info, map[string]float64{"overall": 50})
	if err != nil {
		t.Fatal(err)
	}
	md, summary := c.Markdown(), c.Summary()
	for _, want := range []string{"NOT CERTIFIED", "Old / TLS refused", "Compared with published targets", "not measurements of those companies", "Excellent", "one server in one data centre"} {
		if !strings.Contains(md, want) {
			t.Errorf("the certificate does not say %q", want)
		}
	}
	if !strings.Contains(summary, "NOT CERTIFIED") || !strings.Contains(summary, "since last run: +") || !strings.Contains(summary, "Failed (1)") {
		t.Errorf("summary:\n%s", summary)
	}
	if strings.ContainsAny(md+summary, "\u2014\u2013") {
		t.Error("a long dash in the certificate")
	}
	if err := c.SaveScores(dir); err != nil {
		t.Fatal(err)
	}
	if prev := check.PreviousScores(dir); math.Abs(prev["overall"]-c.Score.Overall) > 0.01 {
		t.Errorf("scores read back: %v", prev)
	}
	if prev := check.PreviousScores(t.TempDir()); len(prev) != 0 {
		t.Errorf("a first run has earlier scores: %v", prev)
	}
}

// TestLiveParts runs the three parts that call a server in service against
// the real API over a real database: an empty one first, as a new server
// is, then one with places and listings.
func TestLiveParts(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	l := &check.Live{Public: e.Server.URL, Instances: []string{e.Server.URL}, Samples: 4}

	empty := l.Features(ctx)
	if res := find(t, empty, "data.listing"); res.Status != check.Skip {
		t.Errorf("a listing on a server without listings is %s, want skip", res.Status)
	}
	if res := find(t, empty, "data.legal"); res.Status != check.Warn {
		t.Errorf("unpublished legal texts are %s, want a warning", res.Status)
	}
	for _, res := range empty.Results {
		// Nothing hides /readyz here: the test server has no Nginx in front.
		if res.Status == check.Fail && res.ID != "routes.server" {
			t.Errorf("empty server: %s failed: %s", res.ID, res.Measured)
		}
	}
	if empty.Values["features.routes_total"] != float64(len(check.Routes())) {
		t.Errorf("checked %v routes of %d", empty.Values["features.routes_total"], len(check.Routes()))
	}

	if err := loadtest.Seed(ctx, e.App.D.Pool, 2000); err != nil {
		t.Fatal(err)
	}
	if err := e.App.Locations.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if err := loadtest.Seed(ctx, e.App.D.Pool, 10); err != loadtest.ErrNotEmpty {
		t.Fatalf("a second load into the same database: %v, want ErrNotEmpty", err)
	}
	seeded := l.Features(ctx)
	for _, id := range []string{"data.search", "data.count", "data.listing", "unusual", "routes.errors", "instances.ready", "instances.agree"} {
		if res := find(t, seeded, id); res.Status != check.Pass {
			t.Errorf("%s is %s: %s", id, res.Status, res.Measured)
		}
	}

	sec := l.Security(ctx)
	for _, id := range []string{"headers.nosniff", "headers.frame", "headers.request-id", "headers.software", "forged", "hostile", "cors", "limits.trace"} {
		if res := find(t, sec, id); res.Status != check.Pass {
			t.Errorf("%s is %s: %s", id, res.Status, res.Measured)
		}
	}
	// The test server speaks plain HTTP, which the part must report.
	if res := find(t, sec, "tls.scheme"); res.Status != check.Fail {
		t.Errorf("a plain HTTP address is %s, want fail", res.Status)
	}

	speed := l.Speed(ctx)
	for _, id := range []string{"edge.config", "edge.search", "edge.details", "edge.all", "server.all", "rest.failures", "instance.all"} {
		if res := find(t, speed, id); res.Status == check.Fail || res.Status == check.Skip {
			t.Errorf("%s is %s: %s", id, res.Status, res.Measured)
		}
	}
	if speed.Values["speed.edge.p95_ms"] <= 0 || speed.Values["speed.apdex"] <= 0 {
		t.Errorf("speed values: %v", speed.Values)
	}

	// The details were timed on several listings, so that no single one
	// collects the views of a whole run.
	var views int
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT coalesce(max(views), 0) FROM analytics.daily_stats`).Scan(&views); err != nil {
		t.Fatal(err)
	}
	if views > 8 {
		t.Errorf("one listing collected %d views in one run of the three parts", views)
	}

	// A feature switched off in Settings is a setting, not a fault: its
	// route is left out of the features and of the timing.
	e.Set(settings.FeatureVoiceSearch, false)
	off := &check.Live{Public: e.Server.URL, Samples: 4, Run: "off"}
	features := off.Features(ctx)
	for _, res := range features.Results {
		if res.Status == check.Fail && res.ID != "routes.server" {
			t.Errorf("with voice search off, %s failed: %s", res.ID, res.Measured)
		}
	}
	if !strings.Contains(strings.Join(features.Notes, " "), "switched off in Settings") {
		t.Errorf("the route that was left out is not noted: %v", features.Notes)
	}
	slow := off.Speed(ctx)
	if res := find(t, slow, "edge.parse"); res.Status != check.Skip || !strings.Contains(res.Measured, "switched off") {
		t.Errorf("timing a switched-off feature: %s %s", res.Status, res.Measured)
	}
	if res := find(t, slow, "rest.failures"); res.Status != check.Pass {
		t.Errorf("a switched-off feature counted as failed requests: %s", res.Measured)
	}
	e.Set(settings.FeatureVoiceSearch, true)

	// An address nothing listens on: one failed check and no panic.
	dead := &check.Live{Public: "http://127.0.0.1:1"}
	for _, r := range []*check.Report{dead.Features(ctx), dead.Security(ctx), dead.Speed(ctx)} {
		if len(r.Results) != 1 || r.Results[0].Status != check.Fail {
			t.Errorf("%s against a dead address: %+v", r.Part, r.Results)
		}
	}
}

// TestLoadStages drives the load stages at a small rate against the real
// API with seeded data.
func TestLoadStages(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	if err := loadtest.Seed(ctx, e.App.D.Pool, 3000); err != nil {
		t.Fatal(err)
	}
	if err := e.App.Locations.Load(ctx); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{settings.RateSearch, settings.RateSuggest, settings.RateDetails} {
		e.Set(key, 10000)
	}
	e.Set(settings.RateScrape, 1000)
	old := check.Steps
	check.Steps = []int{20, 40}
	defer func() { check.Steps = old }()
	b := &check.Bench{Base: e.Server.URL + "/v1", StepSeconds: 5}
	r := check.NewReport("load")
	if err := b.Ramp(ctx, r, io.Discard); err != nil {
		t.Fatal(err)
	}
	if res := find(t, r, "ramp.step20.errors"); res.Status != check.Pass {
		t.Errorf("20 requests/s: %s %s", res.Status, res.Measured)
	}
	if r.Values["load.capacity_rps"] != 40 {
		t.Errorf("capacity %v, want 40: %+v", r.Values["load.capacity_rps"], r.Results)
	}
	if err := b.Soak(ctx, r, 30, 15, io.Discard); err != nil {
		t.Fatal(err)
	}
	if res := find(t, r, "soak.errors"); res.Status != check.Pass {
		t.Errorf("soak: %s %s", res.Status, res.Measured)
	}
	// Without the instances' metrics the memory check is skipped, not passed.
	if res := find(t, r, "soak.memory"); res.Status != check.Skip {
		t.Errorf("memory without metrics is %s, want skip", res.Status)
	}
	if err := b.Limiter(ctx, r, io.Discard); err != nil {
		t.Fatal(err)
	}
	if res := find(t, r, "limiter"); res.Status != check.Pass {
		t.Errorf("limiter: %s %s", res.Status, res.Measured)
	}
	if res := find(t, r, "limiter.errors"); res.Status != check.Pass {
		t.Errorf("limiter errors: %s %s", res.Status, res.Measured)
	}

	// A jump from a quiet server to a rate it holds: every request is
	// answered, and the server is as fast as before at once.
	if err := b.Spike(ctx, r, 80, 5, io.Discard); err != nil {
		t.Fatal(err)
	}
	if res := find(t, r, "spike.unanswered"); res.Status != check.Pass {
		t.Errorf("spike, unanswered: %s %s", res.Status, res.Measured)
	}
	if res := find(t, r, "spike.p95"); res.Status != check.Pass {
		t.Errorf("spike, p95: %s %s", res.Status, res.Measured)
	}
	if res := find(t, r, "recovery"); res.Status != check.Pass {
		t.Errorf("recovery: %s %s", res.Status, res.Measured)
	}
	// Without the instances' metrics a restart cannot be seen: skipped.
	if res := find(t, r, "spike.restarts"); res.Status != check.Skip {
		t.Errorf("restarts without metrics is %s, want skip", res.Status)
	}
	if got := r.Values["load.spike.served_pct"]; got < 99 {
		t.Errorf("spike answered %.1f%%, want all", got)
	}

	// A crowd: every user on a connection of their own, asking again and
	// again. The pause is shortened so that the test makes enough requests,
	// and the crowd is small: a test machine is no server.
	b.ThinkMin, b.ThinkMax = 250*time.Millisecond, 750*time.Millisecond
	if err := b.Crowd(ctx, r, 100, 6, io.Discard); err != nil {
		t.Fatal(err)
	}
	if res := find(t, r, "crowd.errors"); res.Status != check.Pass {
		t.Errorf("crowd: %s %s", res.Status, res.Measured)
	}
	if res := find(t, r, "crowd.silent"); res.Status != check.Pass {
		t.Errorf("crowd, users without an answer: %s %s", res.Status, res.Measured)
	}
	// How fast the answers were is the machine's business, not the test's:
	// the finding has to be there.
	find(t, r, "crowd.p95")
	if got := r.Values["load.crowd.users"]; got != 100 {
		t.Errorf("crowd of %v users, want 100", got)
	}
	// 100 users asking every half second on average make about 200
	// requests a second; far fewer means the users did not all ask.
	if got := r.Values["load.crowd.rate"]; got < 60 {
		t.Errorf("the crowd made %.0f requests a second, want over a hundred", got)
	}
	if _, ok := r.Values["load.recovery.seconds"]; !ok {
		t.Error("the recovery time was not recorded")
	}
}

func TestProcessor(t *testing.T) {
	before := check.ParseProcessor("cpu  1000 0 500 8000 500 0 0 0 0 0\ncpu0 1 2 3 4 5 6 7 8 9 10\n")
	after := check.ParseProcessor("cpu  1600 0 700 8100 500 0 80 20 0 0\n")
	// 1,000 ticks passed and 100 of them were idle.
	if busy, ok := check.Busy(before, after); !ok || busy < 89.9 || busy > 90.1 {
		t.Errorf("busy %v %v, want 90", busy, ok)
	}
	for _, text := range []string{"", "cpu 1 2 3", "intr 1 2 3 4 5 6 7 8 9", "cpu a b c d e f g h i"} {
		if _, ok := check.Busy(check.ParseProcessor(text), after); ok {
			t.Errorf("%q was read as a processor line", text)
		}
	}
	if _, ok := check.Busy(after, after); ok {
		t.Error("two readings at the same moment gave a share")
	}
	if said := check.Limit(5000, 97); !strings.Contains(said, "97% busy") || !strings.Contains(said, "ceiling of the machine") {
		t.Error(said)
	}
	if said := check.Limit(5000, 60); !strings.Contains(said, "processor to spare") {
		t.Error(said)
	}
}

// Every Compose file gives a container the same limit for memory and for
// memory and swap together, on the next line: Docker refuses a container
// whose second limit is the smaller, and says so only when it creates it.
func TestComposeMemoryLimits(t *testing.T) {
	files, err := filepath.Glob("../../deploy/docker-compose*.yml")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, "../../deploy/check/docker-compose.bench.yml")
	if _, err := os.Stat(files[len(files)-1]); err != nil {
		t.Skip("the deploy folder is not part of this build")
	}
	limits := 0
	for _, file := range files {
		text, err := os.ReadFile(file) // #nosec G304 -- the project's own Compose files
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(text), "\n")
		for i, line := range lines {
			limit, ok := strings.CutPrefix(strings.TrimSpace(line), "mem_limit:")
			if !ok {
				continue
			}
			limits++
			next := ""
			if i+1 < len(lines) {
				next = strings.TrimSpace(lines[i+1])
			}
			if next != "memswap_limit:"+limit {
				t.Errorf("%s, line %d: mem_limit:%s is followed by %q", filepath.Base(file), i+1, limit, next)
			}
		}
	}
	if limits < 10 {
		t.Errorf("%d memory limits found in %d files: the files are not read as expected", limits, len(files))
	}
}

// k6Summary is the summary k6 writes (deploy/check/k6-mix.js), with the
// counters a run without errors leaves out left out here too.
func k6Summary(requests, errs int, p95 float64) string {
	extra := ""
	if errs > 0 {
		extra = fmt.Sprintf(`,"measured_errors":{"type":"counter","values":{"count":%d,"rate":1}}`, errs)
	}
	return fmt.Sprintf(`{"metrics":{"measured_requests":{"type":"counter","values":{"count":%d,"rate":30}},
		"measured_duration":{"type":"trend","values":{"med":%g,"p(95)":%g,"p(99)":%g,"max":%g}}%s},"state":{}}`,
		requests, p95/2, p95, p95*1.2, p95*2, extra)
}

func TestK6Stage(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	if err := loadtest.Seed(ctx, e.App.D.Pool, 3000); err != nil {
		t.Fatal(err)
	}
	if err := e.App.Locations.Load(ctx); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{settings.RateSearch, settings.RateSuggest, settings.RateDetails} {
		e.Set(key, 10000)
	}
	e.Set(settings.RateScrape, 1000)
	b := &check.Bench{Base: e.Server.URL + "/v1"}
	stage := func(summary string) *check.Report {
		t.Helper()
		r := check.NewReport("load")
		if err := b.K6(ctx, r, strings.NewReader(summary), 30, 6, io.Discard); err != nil {
			t.Fatal(err)
		}
		return r
	}

	// A clean run that the built-in generator confirms.
	r := stage(k6Summary(180, 0, 12))
	for _, id := range []string{"k6.errors", "k6.p95", "k6.sent"} {
		if res := find(t, r, id); res.Status != check.Pass {
			t.Errorf("%s: %s %s", id, res.Status, res.Measured)
		}
	}
	// The summary is fixed and the reference run is real: on a machine that
	// is busy with other tests the two may differ, which is a remark and
	// never a failure.
	if res := find(t, r, "k6.agreement"); res.Status == check.Fail {
		t.Errorf("k6.agreement: %s %s", res.Status, res.Measured)
	}
	if r.Values["load.k6.p95_ms"] != 12 || r.Values["load.k6.reference_p95_ms"] <= 0 {
		t.Errorf("values %v", r.Values)
	}

	// Server errors in k6's run fail, and the built-in generator, which
	// sees none, does not agree: neither tool is taken for right.
	r = stage(k6Summary(180, 9, 12))
	if res := find(t, r, "k6.errors"); res.Status != check.Fail {
		t.Errorf("9 errors of 180: %s", res.Status)
	}
	if res := find(t, r, "k6.agreement"); res.Status != check.Warn {
		t.Errorf("tools that disagree on errors: %s", res.Status)
	}

	// A p95 far from what the built-in generator measures is a remark.
	r = stage(k6Summary(180, 0, 900))
	if res := find(t, r, "k6.agreement"); res.Status != check.Warn {
		t.Errorf("tools that disagree on speed: %s %s", res.Status, res.Measured)
	}

	// k6 could not keep the rate: fewer requests than were due.
	r = stage(k6Summary(120, 0, 12))
	if res := find(t, r, "k6.sent"); res.Status != check.Fail {
		t.Errorf("120 of 180 requests sent: %s", res.Status)
	}

	// A summary that is empty, cut off, or holds no request is a failed
	// check, never a pass and never a crash.
	for name, summary := range map[string]string{
		"empty":       "",
		"cut off":     `{"metrics":{"measured_requests":{"values":{"count":18`,
		"not JSON":    "level=error msg=\"script exception\"",
		"no requests": `{"metrics":{},"state":{}}`,
		"no times":    `{"metrics":{"measured_requests":{"values":{"count":180}}}}`,
	} {
		r = stage(summary)
		if res := find(t, r, "k6"); res.Status != check.Fail {
			t.Errorf("%s summary: %s", name, res.Status)
		}
		if len(r.Results) != 1 {
			t.Errorf("%s summary: %d findings, want only the failure", name, len(r.Results))
		}
	}
}

// TestK6Script runs the real k6 with the script of the bench against a test
// server and reads its summary, so that the script, the summary format of
// the k6 version in use and the reader are known to fit together:
//
//	BM_K6=/path/to/k6 go test -run TestK6Script ./internal/check
func TestK6Script(t *testing.T) {
	k6 := os.Getenv("BM_K6")
	if k6 == "" {
		t.Skip("set BM_K6 to the k6 program to run its script against a test server")
	}
	e := apptest.New(t)
	ctx := context.Background()
	if err := loadtest.Seed(ctx, e.App.D.Pool, 3000); err != nil {
		t.Fatal(err)
	}
	if err := e.App.Locations.Load(ctx); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{settings.RateSearch, settings.RateSuggest, settings.RateDetails} {
		e.Set(key, 10000)
	}
	e.Set(settings.RateScrape, 1000)
	cmd := exec.CommandContext(ctx, k6, "run", "--quiet", "--no-usage-report", "--no-color",
		"-e", "BASE="+e.Server.URL+"/v1", "-e", "RATE=40", "-e", "DURATION=8", "../../deploy/check/k6-mix.js") // #nosec G204 -- the k6 program the developer names
	var log bytes.Buffer
	cmd.Stderr = &log
	summary, err := cmd.Output()
	if err != nil {
		t.Fatalf("k6: %v\n%s", err, log.String())
	}
	b := &check.Bench{Base: e.Server.URL + "/v1"}
	r := check.NewReport("load")
	if err := b.K6(ctx, r, bytes.NewReader(summary), 40, 8, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"k6.errors", "k6.p95", "k6.sent", "k6.agreement"} {
		if res := find(t, r, id); res.Status != check.Pass {
			t.Errorf("%s: %s %s", id, res.Status, res.Measured)
		}
	}
	t.Logf("k6 p95 %.1f ms, built-in generator p95 %.1f ms", r.Values["load.k6.p95_ms"], r.Values["load.k6.reference_p95_ms"])
}
