// Package check measures a running BricksMela server and grades what it
// finds: whether every route answers as specified, how the public address
// resists misuse, how fast it answers, what it carries under load, and how
// the result compares with targets other companies have published. The
// scripts in deploy/check run it through cmd/check ("bm check").
//
// Every part writes its findings as lines of one file per part, so the parts
// written in Bash (code, health) and the ones written in Go share one format
// and the certificate is built from files, not from a running program.
package check

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Status is the outcome of one check.
type Status string

const (
	Pass Status = "pass"
	Warn Status = "warn"
	Fail Status = "fail"
	// Skip is a check that could not be made (nothing to measure, a part of
	// the server that is not set up). It earns no points and loses none.
	Skip Status = "skip"
)

// Categories of the certificate.
const (
	Correctness = "correctness"
	Security    = "security"
	Speed       = "speed"
	Smoothness  = "smoothness"
	Capacity    = "capacity"
	Stability   = "stability"
	Balance     = "balance"
	Health      = "health"
)

// Result is one check and what it found.
type Result struct {
	Part     string
	Category string
	ID       string
	Title    string
	Status   Status
	// Points is the share of Weight the check earned, from 0 to 1.
	Points   float64
	Weight   float64
	Measured string
	Target   string
}

// Report is everything one part found.
type Report struct {
	Part    string
	Results []Result
	// Values are the measurements other parts and the certificate read by
	// name, e.g. "speed.edge.p95_ms".
	Values map[string]float64
	Notes  []string
}

// NewReport starts the report of a part.
func NewReport(part string) *Report {
	return &Report{Part: part, Values: map[string]float64{}}
}

// Check records a yes-or-no finding.
func (r *Report) Check(category, id, title string, ok bool, measured, target string) Result {
	status, points := Fail, 0.0
	if ok {
		status, points = Pass, 1
	}
	return r.add(Result{Category: category, ID: id, Title: title, Status: status, Points: points, Weight: 1, Measured: measured, Target: target})
}

// Share records a finding that holds for some of several things, such as
// routes: full marks when it holds for all of them.
func (r *Report) Share(category, id, title string, ok, total int, measured, target string) Result {
	if total == 0 {
		return r.Skipped(category, id, title, "nothing to check")
	}
	res := Result{Category: category, ID: id, Title: title, Status: Fail, Points: float64(ok) / float64(total), Weight: 1,
		Measured: measured, Target: target}
	if ok == total {
		res.Status = Pass
	}
	return r.add(res)
}

// Grade records a measurement that is better when lower: full marks at or
// under full, none at or over zero, and in proportion between the two. A
// result between the two is a warning, not a failure.
func (r *Report) Grade(category, id, title string, value, full, zero float64, unit string) Result {
	points := 1.0
	switch {
	case value <= full:
	case value >= zero:
		points = 0
	default:
		points = (zero - value) / (zero - full)
	}
	return r.graded(category, id, title, points, number(value)+" "+unit, "at most "+number(full)+" "+unit)
}

// GradeHigh is Grade for a measurement that is better when higher.
func (r *Report) GradeHigh(category, id, title string, value, full, zero float64, unit string) Result {
	points := 1.0
	switch {
	case value >= full:
	case value <= zero:
		points = 0
	default:
		points = (value - zero) / (full - zero)
	}
	return r.graded(category, id, title, points, number(value)+" "+unit, "at least "+number(full)+" "+unit)
}

func (r *Report) graded(category, id, title string, points float64, measured, target string) Result {
	status := Warn
	switch {
	case points >= 1:
		status = Pass
	case points <= 0:
		status = Fail
	}
	return r.add(Result{Category: category, ID: id, Title: title, Status: status, Points: points, Weight: 1, Measured: measured, Target: target})
}

// Warned records a finding that needs attention and blocks nothing. It
// earns half of its weight.
func (r *Report) Warned(category, id, title, measured, target string) Result {
	return r.add(Result{Category: category, ID: id, Title: title, Status: Warn, Points: 0.5, Weight: 1, Measured: measured, Target: target})
}

// Skipped records a check that could not be made, and why.
func (r *Report) Skipped(category, id, title, why string) Result {
	return r.add(Result{Category: category, ID: id, Title: title, Status: Skip, Weight: 1, Measured: why})
}

func (r *Report) add(res Result) Result {
	res.Part = r.Part
	r.Results = append(r.Results, res)
	return res
}

// Set stores a named measurement.
func (r *Report) Set(name string, value float64) { r.Values[name] = value }

// Note adds a remark the certificate prints under the part.
func (r *Report) Note(format string, args ...any) {
	r.Notes = append(r.Notes, fmt.Sprintf(format, args...))
}

// Failed counts the checks that failed.
func (r *Report) Failed() int {
	n := 0
	for _, res := range r.Results {
		if res.Status == Fail {
			n++
		}
	}
	return n
}

// number prints a measurement without digits nobody reads.
func number(v float64) string {
	switch {
	case v == float64(int64(v)) && v < 1e15 && v > -1e15:
		return strconv.FormatInt(int64(v), 10)
	case v >= 100 || v <= -100:
		return strconv.FormatFloat(v, 'f', 0, 64)
	case v >= 10 || v <= -10:
		return strconv.FormatFloat(v, 'f', 1, 64)
	default:
		return strconv.FormatFloat(v, 'f', 2, 64)
	}
}

// The file of a part holds one finding per line, fields separated by tabs:
//
//	R  category  id  status  points  weight  measured  target  title
//	V  name  value
//	N  remark
//
// The Bash parts write the same lines (deploy/check/lib.sh).

// clean keeps a field on one line and inside its column.
func clean(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\t' || r == '\n' || r == '\r' }), " ")
}

// WriteTo writes the report in the file format.
func (r *Report) WriteTo(w io.Writer) (int64, error) {
	var b strings.Builder
	for _, res := range r.Results {
		fmt.Fprintf(&b, "R\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", clean(res.Category), clean(res.ID), res.Status,
			strconv.FormatFloat(res.Points, 'f', 4, 64), strconv.FormatFloat(res.Weight, 'f', 2, 64),
			clean(res.Measured), clean(res.Target), clean(res.Title))
	}
	names := make([]string, 0, len(r.Values))
	for name := range r.Values {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(&b, "V\t%s\t%s\n", clean(name), strconv.FormatFloat(r.Values[name], 'f', -1, 64))
	}
	for _, note := range r.Notes {
		fmt.Fprintf(&b, "N\t%s\n", clean(note))
	}
	n, err := io.WriteString(w, b.String())
	return int64(n), err
}

// Save writes the report as <dir>/<part>.tsv, replacing an earlier one.
func (r *Report) Save(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	var b strings.Builder
	if _, err := r.WriteTo(&b); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, r.Part+".tsv"), []byte(b.String()), 0o640) // #nosec G306 -- a report, read by the operator's group
}

// Parse reads the file format. A line it cannot read is an error: a result
// that was dropped silently would raise the score.
func Parse(part string, in io.Reader) (*Report, error) {
	r := NewReport(part)
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for line := 1; sc.Scan(); line++ {
		text := sc.Text()
		if strings.TrimSpace(text) == "" {
			continue
		}
		f := strings.Split(text, "\t")
		switch {
		case f[0] == "R" && len(f) == 9:
			points, err1 := strconv.ParseFloat(f[4], 64)
			weight, err2 := strconv.ParseFloat(f[5], 64)
			status := Status(f[3])
			known := status == Pass || status == Warn || status == Fail || status == Skip
			if err1 != nil || err2 != nil || !known || points < 0 || points > 1 || weight < 0 {
				return nil, fmt.Errorf("%s.tsv line %d: not a result line", part, line)
			}
			// A result in an area the certificate does not score would be
			// left out of it, a failure included.
			if !scored(f[1]) {
				return nil, fmt.Errorf("%s.tsv line %d: %q is not an area of the certificate", part, line, f[1])
			}
			r.Results = append(r.Results, Result{Part: part, Category: f[1], ID: f[2], Status: status, Points: points,
				Weight: weight, Measured: f[6], Target: f[7], Title: f[8]})
		case f[0] == "V" && len(f) == 3:
			v, err := strconv.ParseFloat(f[2], 64)
			if err != nil {
				return nil, fmt.Errorf("%s.tsv line %d: %q is not a number", part, line, f[2])
			}
			r.Values[f[1]] = v
		case f[0] == "N" && len(f) == 2:
			r.Notes = append(r.Notes, f[1])
		default:
			return nil, fmt.Errorf("%s.tsv line %d: not a result, value or note line", part, line)
		}
	}
	return r, sc.Err()
}

// Parts in the order the certificate lists them.
var Parts = []string{"code", "health", "features", "security", "speed", "load"}

// Load reads the reports of every part that left one in dir.
func Load(dir string) ([]*Report, error) {
	var out []*Report
	for _, part := range Parts {
		f, err := os.Open(filepath.Join(dir, part+".tsv")) // #nosec G304 -- the run folder the operator names
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		r, err := Parse(part, f)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}
