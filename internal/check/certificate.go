package check

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Info says which server and which code a certificate is about.
type Info struct {
	Server  string
	Address string // the public address that was measured
	Version string
	Commit  string
	RunID   string
	Profile string
	At      time.Time
}

// Certificate is a graded run, ready to print.
type Certificate struct {
	Info     Info
	Reports  []*Report
	Score    Score
	Values   map[string]float64
	Compared []Compared
	// Previous is the score table of the run before, by category name and
	// "overall"; empty on a first run.
	Previous map[string]float64
}

// Build grades the reports found in the run folder.
func Build(dir string, info Info, previous map[string]float64) (*Certificate, error) {
	reports, err := Load(dir)
	if err != nil {
		return nil, err
	}
	values := Values(reports)
	return &Certificate{Info: info, Reports: reports, Score: Compute(reports), Values: values,
		Compared: Compare(values), Previous: previous}, nil
}

// measurement is a line of the certificate's table of key numbers.
type measurement struct {
	label, value, unit string
}

var measurements = []measurement{
	{"Tests run", "code.tests_total", ""},
	{"Tests failed", "code.tests_failed", ""},
	{"Statements run by each package's own tests", "code.coverage_pct", "%"},
	{"Routes checked on the live server", "features.routes_total", ""},
	{"Request through Cloudflare, typical (p50)", "speed.edge.p50_ms", "ms"},
	{"Request through Cloudflare, p95", "speed.edge.p95_ms", "ms"},
	{"Request through Cloudflare, p99", "speed.edge.p99_ms", "ms"},
	{"Time inside the API, p95", "speed.server.p95_ms", "ms"},
	{"First byte on a new connection", "speed.edge.cold_ms", "ms"},
	{"Apdex (T = 100 ms)", "speed.apdex", ""},
	{"Listings in the load bench", "load.listings", ""},
	{"Highest step answered correctly and on time", "load.capacity_rps", "requests/s"},
	{"High load step", "load.high.rate", "requests/s"},
	{"High load, p95", "load.high.p95_ms", "ms"},
	{"High load, p99.9", "load.high.p999_ms", "ms"},
	{"High load, server errors", "load.high.error_pct", "%"},
	{"Peak load step", "load.peak.rate", "requests/s"},
	{"Peak load, p95", "load.peak.p95_ms", "ms"},
	{"Peak load, server errors", "load.peak.error_pct", "%"},
	{"Soak, length", "load.soak.seconds", "s"},
	{"Soak, memory change of the API", "load.soak.memory_growth_pct", "%"},
	{"Soak, p95 at the end against the start", "load.soak.drift_pct", "%"},
	{"Crowd, users online at once", "load.crowd.users", "users"},
	{"Crowd, requests they made", "load.crowd.rate", "requests/s"},
	{"Crowd, p95", "load.crowd.p95_ms", "ms"},
	{"Crowd, p99", "load.crowd.p99_ms", "ms"},
	{"Crowd, server errors", "load.crowd.error_pct", "%"},
	{"Spike, rate", "load.spike.rate", "requests/s"},
	{"Spike, requests answered", "load.spike.served_pct", "%"},
	{"Spike, requests refused at once", "load.spike.refused_pct", "%"},
	{"Spike, requests left without an answer", "load.spike.unanswered_pct", "%"},
	{"Recovery after the spike", "load.recovery.seconds", "s"},
	{"k6, rate", "load.k6.rate", "requests/s"},
	{"k6, p95", "load.k6.p95_ms", "ms"},
	{"Built-in generator at the same rate, p95", "load.k6.reference_p95_ms", "ms"},
	{"Requests on the busier instance", "load.balance.max_share_pct", "%"},
	{"Errors while one instance was down", "load.failover.error_pct", "%"},
	{"Uptime of the version in service, recorded by monitoring", "health.availability_pct", "%"},
	{"Days behind that figure", "health.availability_days", "days"},
	{"Memory in use", "health.memory_used_pct", "%"},
	{"Disk in use", "health.disk_used_pct", "%"},
	{"Age of the newest backup", "health.backup_age_hours", "hours"},
}

// structural are the properties of the companies' platforms a single server
// cannot have, whatever its measurements are.
var structural = []string{
	"Several data centres and regions: this is one server in one data centre. If it or its site fails, the service stops until it is restored from backup.",
	"Automatic scaling: capacity here is what this one server has. The load figures above are its ceiling.",
	"Measurements from where the users are: these numbers were taken on the server itself and from its own network, not from phones across India.",
	"Staff on call day and night, and years of recorded uptime: the uptime figure above covers only the days since the version in service was deployed.",
}

func (c *Certificate) delta(name string, now float64) string {
	before, ok := c.Previous[name]
	if !ok {
		return ""
	}
	d := now - before
	switch {
	case d > 0.05:
		return fmt.Sprintf("+%.1f", d)
	case d < -0.05:
		return fmt.Sprintf("%.1f", d)
	default:
		return "same"
	}
}

func cell(s string) string { return strings.ReplaceAll(s, "|", "/") }

// Markdown is the certificate as a document.
func (c *Certificate) Markdown() string {
	var b strings.Builder
	s := c.Score
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	p("# BricksMela server certificate")
	p("")
	p("| | |")
	p("|---|---|")
	p("| Verdict | **%s** |", s.Verdict)
	if s.Verdict == Incomplete && s.Covered == 0 {
		p("| Score | nothing was measured |")
	} else {
		p("| Score | **%.1f of 100**, grade %s |", s.Overall, s.Grade)
		p("| Measured | %.0f%% of the score's weight |", s.Covered)
	}
	p("| Server | %s |", cell(c.Info.Server))
	if c.Info.Address != "" {
		p("| Address | %s |", cell(c.Info.Address))
	}
	p("| Version | %s (commit %s) |", cell(c.Info.Version), cell(c.Info.Commit))
	p("| Run | %s, %s profile, %s |", cell(c.Info.RunID), cell(c.Info.Profile), c.Info.At.UTC().Format("2 January 2006 15:04 UTC"))
	p("")
	switch s.Verdict {
	case Certified:
		p("Every area was measured, no check failed or needs attention, and the score is %.0f or more.", certifiedScore)
	case CertifiedWithRemarks:
		p("Every area was measured and no check failed. The remarks below need attention.")
	case NotCertified:
		if len(s.Failed) > 0 {
			p("%d check(s) failed. They are listed below and must be put right before this server is certified.", len(s.Failed))
		} else {
			p("No check failed, but the score is under %.0f.", remarksScore)
		}
	default:
		p("Not every area was measured, so this is a partial result and no certificate. Run `bm check` without naming parts for a full one.")
	}
	p("")
	p("## Scores")
	p("")
	p("| Area | Weight | Score | Passed | Attention | Failed | Since last run |")
	p("|---|---:|---:|---:|---:|---:|---|")
	for _, cs := range s.Categories {
		if !cs.Measured {
			p("| %s | %.0f | not measured | | | | |", cs.Title, cs.Weight)
			continue
		}
		p("| %s | %.0f | %.1f | %d | %d | %d | %s |", cs.Title, cs.Weight, cs.Score, cs.Passed, cs.Warned, cs.Failed, c.delta(cs.Name, cs.Score))
	}
	p("| **Overall** | 100 | **%.1f** | | | %d | %s |", s.Overall, len(s.Failed), c.delta("overall", s.Overall))
	p("")
	p("## Key measurements")
	p("")
	p("| Measurement | Value |")
	p("|---|---:|")
	shown := 0
	for _, m := range measurements {
		v, ok := c.Values[m.value]
		if !ok {
			continue
		}
		shown++
		text := number(v)
		if m.value == "health.availability_pct" {
			// Uptime is told apart in its third decimal.
			text = strconv.FormatFloat(v, 'f', 3, 64)
		}
		p("| %s | %s |", m.label, strings.TrimSpace(text+" "+m.unit))
	}
	if shown == 0 {
		p("| none of the measuring parts ran | |")
	}
	p("")
	p("## Compared with published targets")
	p("")
	p("These are numbers Google, Amazon and others state in public documents: design guidelines, examples in their books and papers, and the uptime they promise their own customers. They are not measurements of those companies' systems. The table shows whether this server, as measured in this run, is inside each of them.")
	p("")
	p("| Published by | Target | This server | Result | Closeness |")
	p("|---|---|---|---|---:|")
	for _, cmp := range c.Compared {
		result, closeness := "not measured", ""
		if cmp.Measured {
			closeness = fmt.Sprintf("%.0f%%", cmp.Closeness)
			result = "outside"
			if cmp.Met {
				result = "inside"
			}
		}
		p("| %s: %s (%s) | %s | %s: %s | %s | %s |", cmp.Company, cmp.Name, cmp.Basis, cmp.Target, cmp.What, cmp.got(), result, closeness)
	}
	p("")
	if met, measured, mean, ok := Closeness(c.Compared); ok {
		p("Inside %d of the %d targets that could be measured. Mean closeness: **%.0f%%** (100%% for a target that is met; otherwise the target over the measurement for times, and the allowed downtime over the measured downtime for uptime).", met, measured, mean)
	} else {
		p("None of these could be measured in this run.")
	}
	if apdex, ok := c.Values["speed.apdex"]; ok {
		p("")
		p("Apdex, the industry's satisfaction score (apdex.org), with a threshold of %.0f ms: **%.2f**, rated %s.", ApdexT, apdex, ApdexRating(apdex))
	}
	p("")
	p("What those companies have and this server does not, whatever it measures:")
	p("")
	for _, line := range structural {
		p("- %s", line)
	}
	p("")
	list := func(title, empty string, results []Result) {
		p("## %s", title)
		p("")
		if len(results) == 0 {
			p("%s", empty)
			p("")
			return
		}
		p("| Area | Check | Found | Wanted |")
		p("|---|---|---|---|")
		for _, r := range results {
			p("| %s | %s | %s | %s |", r.Category, cell(r.Title), cell(r.Measured), cell(r.Target))
		}
		p("")
	}
	list("Failed checks", "None.", s.Failed)
	list("Needs attention", "Nothing.", s.Warned)
	list("Not measured", "Every check could be made.", s.Skipped)
	var notes []string
	for _, r := range c.Reports {
		for _, n := range r.Notes {
			notes = append(notes, r.Part+": "+n)
		}
	}
	if len(notes) > 0 {
		p("## Remarks")
		p("")
		for _, n := range notes {
			p("- %s", n)
		}
		p("")
	}
	p("## How the score is made")
	p("")
	p("Each check earns its points in full, in part or not at all: a yes-or-no check earns all or nothing, and a measurement earns everything at its target and nothing at its limit, in proportion between the two. An area's score is the points earned out of the points of the checks that were made. A check that could not be made counts on neither side and is listed above. The overall score is the mean of the areas by their weights.")
	p("")
	p("The verdict is %s when every area was measured, no check failed or needs attention and the score is %.0f or more; %s when no check failed and the score is %.0f or more; %s when any check failed or the score is lower; and %s when an area was not measured.", Certified, certifiedScore, CertifiedWithRemarks, remarksScore, NotCertified, Incomplete)
	p("")
	p("## All checks")
	p("")
	p("| Part | Area | Result | Check | Found | Wanted |")
	p("|---|---|---|---|---|---|")
	for _, r := range c.Reports {
		for _, res := range r.Results {
			p("| %s | %s | %s | %s | %s | %s |", res.Part, res.Category, res.Status, cell(res.Title), cell(res.Measured), cell(res.Target))
		}
	}
	return b.String()
}

// Summary is the certificate for the terminal: the verdict, the scores and
// what needs doing.
func (c *Certificate) Summary() string {
	var b strings.Builder
	s := c.Score
	p := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	rule := strings.Repeat("=", 72)
	p("%s", rule)
	p("  BRICKSMELA SERVER CERTIFICATE")
	p("  %s, version %s (commit %s)", c.Info.Server, c.Info.Version, c.Info.Commit)
	p("  %s, %s profile", c.Info.At.UTC().Format("2 January 2006 15:04 UTC"), c.Info.Profile)
	p("%s", rule)
	p("  Verdict   %s", s.Verdict)
	if s.Covered > 0 {
		line := fmt.Sprintf("  Score     %.1f of 100, grade %s", s.Overall, s.Grade)
		if d := c.delta("overall", s.Overall); d != "" {
			line += " (since last run: " + d + ")"
		}
		p("%s", line)
		if s.Covered < 100 {
			p("  Measured  %.0f%% of the score's weight", s.Covered)
		}
	}
	p("")
	p("  %-28s %6s %8s  %s", "Area", "Weight", "Score", "passed / attention / failed")
	for _, cs := range s.Categories {
		if !cs.Measured {
			p("  %-28s %6.0f %8s", cs.Title, cs.Weight, "not run")
			continue
		}
		p("  %-28s %6.0f %8.1f  %d / %d / %d", cs.Title, cs.Weight, cs.Score, cs.Passed, cs.Warned, cs.Failed)
	}
	p("")
	if met, measured, mean, ok := Closeness(c.Compared); ok {
		p("  Published targets of Google, Amazon and others: inside %d of %d measured,", met, measured)
		p("  mean closeness %.0f%%. These are their published numbers, not measurements", mean)
		p("  of their systems; one server cannot match their scale or redundancy.")
		p("")
	}
	show := func(title string, results []Result, limit int) {
		if len(results) == 0 {
			return
		}
		p("  %s (%d)", title, len(results))
		for i, r := range results {
			if i == limit {
				p("    and %d more: see the certificate file", len(results)-limit)
				break
			}
			line := "    " + r.Category + ": " + r.Title
			if r.Measured != "" {
				line += ": " + r.Measured
			}
			if r.Target != "" {
				line += " (wanted " + r.Target + ")"
			}
			p("%s", line)
		}
		p("")
	}
	show("Failed", s.Failed, 20)
	show("Needs attention", s.Warned, 12)
	p("%s", rule)
	return b.String()
}

// SaveScores writes the score table of this run, which the next run reads
// to show what changed.
func (c *Certificate) SaveScores(dir string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "overall\t%.2f\n", c.Score.Overall)
	for _, cs := range c.Score.Categories {
		if cs.Measured {
			fmt.Fprintf(&b, "%s\t%.2f\n", cs.Name, cs.Score)
		}
	}
	// Read by "bm check history"; PreviousScores skips it, as it is no number.
	fmt.Fprintf(&b, "verdict\t%s\n", c.Score.Verdict)
	return os.WriteFile(filepath.Join(dir, "scores.tsv"), []byte(b.String()), 0o640) // #nosec G306 -- a report, read by the operator's group
}

// PreviousScores reads the score table an earlier run left in dir. A missing
// or unreadable file is a first run: nothing to compare with.
func PreviousScores(dir string) map[string]float64 {
	out := map[string]float64{}
	if dir == "" {
		return out
	}
	f, err := os.Open(filepath.Join(dir, "scores.tsv")) // #nosec G304 -- the run folder the operator names
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, value, ok := strings.Cut(sc.Text(), "\t")
		if v, err := strconv.ParseFloat(value, 64); ok && err == nil {
			out[name] = v
		}
	}
	return out
}
