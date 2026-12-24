package check

import (
	"os"
	"strconv"
	"strings"
)

// Processor is the time the server's processors have spent since it
// started, in the kernel's ticks: all of it, and the part of it spent idle.
// A container reads the whole server's figures here, not its own.
type Processor struct {
	total, idle float64
	ok          bool
}

// processor reads the first line of /proc/stat. On a system without that
// file (the tests run on other systems too) ok stays false.
func processor() Processor {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return Processor{}
	}
	return ParseProcessor(string(data))
}

// ParseProcessor reads the "cpu" line of /proc/stat: user, nice, system,
// idle, waiting for the disk, the two kinds of interrupt and the time taken
// by other tenants of the host. The guest fields after them are part of
// user and nice already.
func ParseProcessor(text string) Processor {
	line, _, _ := strings.Cut(text, "\n")
	fields := strings.Fields(line)
	if len(fields) < 9 || fields[0] != "cpu" {
		return Processor{}
	}
	var p Processor
	for i, f := range fields[1:9] {
		n, err := strconv.ParseFloat(f, 64)
		if err != nil {
			return Processor{}
		}
		p.total += n
		if i == 3 || i == 4 {
			p.idle += n
		}
	}
	p.ok = true
	return p
}

// Busy is the share of the time between two readings in which the server's
// processors were not idle, in percent.
func Busy(before, after Processor) (float64, bool) {
	span := after.total - before.total
	if !before.ok || !after.ok || span <= 0 {
		return 0, false
	}
	return 100 * (1 - (after.idle-before.idle)/span), true
}
