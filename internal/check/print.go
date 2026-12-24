package check

import (
	"fmt"
	"io"
)

// Print lists the results of a report from index from on, one per line, the
// way the server's other commands report: what was checked, what was found
// and, when it is not a pass, what was wanted.
func (r *Report) Print(w io.Writer, from int) {
	for _, res := range r.Results[min(from, len(r.Results)):] {
		word := map[Status]string{Pass: "ok", Warn: "attention", Fail: "FAILED", Skip: "skipped"}[res.Status]
		line := fmt.Sprintf("    %-9s  %s", word, res.Title)
		if res.Measured != "" {
			line += ": " + res.Measured
		}
		if res.Status != Pass && res.Status != Skip && res.Target != "" {
			line += " (wanted " + res.Target + ")"
		}
		fmt.Fprintln(w, line)
	}
}
