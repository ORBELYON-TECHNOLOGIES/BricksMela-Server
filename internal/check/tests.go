package check

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Tests reads the event stream of "go test -json" and records what the
// tests did: how many ran, which failed, and every package that did not
// build. A stream that ends without a single test is a failure, not a pass.
//
// exit is the status "go test" ended with. A run that was stopped half way
// (out of memory, out of disk) leaves the events of the tests that had
// passed by then and nothing else, so a status other than 0 without a
// single failure in the stream is a failure of its own.
func Tests(r *Report, events io.Reader, exit int) error {
	type event struct {
		Action  string
		Package string
		Test    string
	}
	var passed, failed, skipped int
	var failures, broken []string
	packages := map[string]string{}
	sc := bufio.NewScanner(events)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for sc.Scan() {
		var e event
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		switch {
		case e.Test == "" && (e.Action == "pass" || e.Action == "fail" || e.Action == "skip"):
			packages[e.Package] = e.Action
		case e.Test != "" && e.Action == "pass":
			passed++
		case e.Test != "" && e.Action == "skip":
			skipped++
		case e.Test != "" && e.Action == "fail":
			failed++
			failures = append(failures, shortPackage(e.Package)+" "+e.Test)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	tested := 0
	for pkg, action := range packages {
		switch action {
		case "fail":
			broken = append(broken, shortPackage(pkg))
		case "pass":
			tested++
		}
	}
	sort.Strings(failures)
	sort.Strings(broken)
	r.Set("code.tests_total", float64(passed+failed))
	r.Set("code.tests_failed", float64(failed))
	r.Set("code.tests_skipped", float64(skipped))
	r.Set("code.packages", float64(len(packages)))
	measured := fmt.Sprintf("%d passed, %d failed, %d skipped", passed, failed, skipped)
	if len(failures) > 0 {
		measured += ": " + strings.Join(failures[:min(8, len(failures))], ", ")
	}
	// Ten times the weight of a single check: the tests are most of what
	// is known about the code.
	if passed+failed == 0 {
		r.Check(Correctness, "tests", "Unit and integration tests, with a real database", false, "no test ran", "every test passes")
	} else {
		r.Share(Correctness, "tests", "Unit and integration tests, with a real database", passed, passed+failed, measured, "every test passes")
	}
	r.Results[len(r.Results)-1].Weight = 10
	measured = fmt.Sprintf("%d of %d", tested, tested+len(broken))
	if len(broken) > 0 {
		measured += ": failed " + strings.Join(broken, ", ")
	}
	r.Share(Correctness, "packages", "Every package builds and its tests pass", tested, tested+len(broken), measured, "every package")
	if exit != 0 && failed == 0 && len(broken) == 0 {
		r.Check(Correctness, "tests.completed", "The test run reached its end", false,
			fmt.Sprintf("go test ended with status %d and reported no failed test: it was stopped before its end", exit), "a complete run")
		r.Results[len(r.Results)-1].Weight = 10
	}
	return nil
}

func shortPackage(pkg string) string {
	return strings.TrimPrefix(pkg, "bricksmela/backend/")
}
