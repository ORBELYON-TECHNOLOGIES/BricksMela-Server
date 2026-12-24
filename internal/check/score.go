package check

import (
	"sort"
)

// Category is one line of the certificate's score table.
type Category struct {
	Name   string
	Title  string
	Weight float64
	// Asks is the question the category answers, in the reader's words.
	Asks string
}

// Categories are the areas that are scored, with their share of the overall
// score. The weights add up to 100.
var Categories = []Category{
	{Correctness, "Correctness", 20, "Does the code do what it should? Static checks, unit and integration tests, every route's answer."},
	{Security, "Security", 15, "Does the public address resist misuse, and is the server locked down?"},
	{Speed, "Speed", 15, "How long does one request take when the server is not busy?"},
	{Smoothness, "Smoothness", 10, "Are the slow requests close to the typical one, with and without load?"},
	{Capacity, "Capacity under load", 15, "How many requests per second are answered correctly and on time?"},
	{Stability, "Stability", 10, "Does it stay the same over time: memory, speed, restarts, uptime?"},
	{Balance, "Load balance and failover", 5, "Is work shared between the instances, and does one carry on when the other stops?"},
	{Health, "Server health", 10, "Resources, database, backups and monitoring of the live server."},
}

// CategoryScore is what a category earned.
type CategoryScore struct {
	Category
	// Measured is false when no check of the category was made.
	Measured                 bool
	Score                    float64 // 0 to 100
	Passed, Warned, Failed   int
	Skipped                  int
	pointsEarned, pointsOpen float64
}

// Verdicts of a certificate.
const (
	Certified            = "CERTIFIED"
	CertifiedWithRemarks = "CERTIFIED WITH REMARKS"
	NotCertified         = "NOT CERTIFIED"
	Incomplete           = "INCOMPLETE"
)

// Thresholds of the verdict.
const (
	certifiedScore = 90.0
	remarksScore   = 75.0
)

// Score is the graded outcome of a run.
type Score struct {
	Categories []CategoryScore
	// Overall is the weighted mean of the categories that were measured.
	Overall float64
	// Covered is the share of the total weight that was measured, 0 to 100.
	Covered float64
	Grade   string
	Verdict string
	Failed  []Result
	Warned  []Result
	Skipped []Result
}

// Compute grades the reports of a run.
//
// scored reports whether a name is one of the areas that are scored.
func scored(name string) bool {
	for _, c := range Categories {
		if c.Name == name {
			return true
		}
	}
	return false
}

// A category's score is the weight of its checks that was earned, out of the
// weight of the checks that were made. A skipped check counts on neither
// side. The overall score is the mean of the measured categories by their
// weights. A category nobody measured lowers the coverage, not the score,
// and a run that did not measure every category is never certified.
func Compute(reports []*Report) Score {
	by := map[string]*CategoryScore{}
	s := Score{}
	for _, c := range Categories {
		by[c.Name] = &CategoryScore{Category: c}
	}
	for _, r := range reports {
		for _, res := range r.Results {
			c, ok := by[res.Category]
			if !ok {
				continue
			}
			switch res.Status {
			case Skip:
				c.Skipped++
				s.Skipped = append(s.Skipped, res)
				continue
			case Pass:
				c.Passed++
			case Warn:
				c.Warned++
				s.Warned = append(s.Warned, res)
			case Fail:
				c.Failed++
				s.Failed = append(s.Failed, res)
			}
			c.Measured = true
			c.pointsEarned += res.Points * res.Weight
			c.pointsOpen += res.Weight
		}
	}
	var earned, measuredWeight, totalWeight float64
	for _, c := range Categories {
		cs := by[c.Name]
		totalWeight += c.Weight
		if cs.Measured && cs.pointsOpen > 0 {
			cs.Score = 100 * cs.pointsEarned / cs.pointsOpen
			earned += cs.Score * c.Weight
			measuredWeight += c.Weight
		} else {
			cs.Measured = false
		}
		s.Categories = append(s.Categories, *cs)
	}
	if measuredWeight > 0 {
		s.Overall = earned / measuredWeight
	}
	s.Covered = 100 * measuredWeight / totalWeight
	s.Grade = grade(s.Overall)
	switch {
	case measuredWeight == 0:
		s.Verdict, s.Grade = Incomplete, "none"
	case len(s.Failed) > 0 || s.Overall < remarksScore:
		s.Verdict = NotCertified
	case measuredWeight < totalWeight:
		s.Verdict = Incomplete
	case s.Overall >= certifiedScore && len(s.Warned) == 0:
		s.Verdict = Certified
	default:
		s.Verdict = CertifiedWithRemarks
	}
	order := func(list []Result) {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Category < list[j].Category })
	}
	order(s.Failed)
	order(s.Warned)
	order(s.Skipped)
	return s
}

// grade is the letter for a score.
func grade(score float64) string {
	switch {
	case score >= 95:
		return "A+"
	case score >= 90:
		return "A"
	case score >= 80:
		return "B"
	case score >= 70:
		return "C"
	case score >= 60:
		return "D"
	default:
		return "E"
	}
}

// Values merges the named measurements of every report.
func Values(reports []*Report) map[string]float64 {
	out := map[string]float64{}
	for _, r := range reports {
		for name, v := range r.Values {
			out[name] = v
		}
	}
	return out
}
