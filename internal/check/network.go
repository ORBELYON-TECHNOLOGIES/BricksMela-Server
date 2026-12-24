package check

import (
	"os"
	"strconv"
	"strings"
)

// Segments are the kernel's counts of TCP segments this network namespace
// sent, and of those it had to send a second time because no acknowledgement
// came in time.
type Segments struct {
	sent, again int64
	ok          bool
}

// tcpSegments reads the counters from /proc/net/snmp. On a system without
// that file (the tests run on other systems too) ok stays false.
func tcpSegments() Segments {
	data, err := os.ReadFile("/proc/net/snmp")
	if err != nil {
		return Segments{}
	}
	return ParseSegments(string(data))
}

// ParseSegments reads the two "Tcp:" lines of /proc/net/snmp: the names of
// the counters and, under them, their values.
func ParseSegments(text string) Segments {
	var names, values []string
	for line := range strings.Lines(text) {
		if !strings.HasPrefix(line, "Tcp:") {
			continue
		}
		if names == nil {
			names = strings.Fields(line)
			continue
		}
		values = strings.Fields(line)
		break
	}
	if len(names) == 0 || len(names) != len(values) {
		return Segments{}
	}
	var s Segments
	found := 0
	for i, name := range names {
		n, err := strconv.ParseInt(values[i], 10, 64)
		if err != nil {
			continue
		}
		switch name {
		case "OutSegs":
			s.sent = n
			found++
		case "RetransSegs":
			s.again = n
			found++
		}
	}
	s.ok = found == 2
	return s
}

// PathLoss records how many of the segments sent between two readings had
// to be sent again. Each such segment holds its request up by about a fifth
// of a second, the time the kernel waits before it sends again, whatever the
// speed of the API: it is the reason for slow requests on a fast server, and
// it lies in the network between this server and Cloudflare, not in the
// software.
func PathLoss(r *Report, before, after Segments) {
	sent, again := after.sent-before.sent, after.again-before.again
	if !before.ok || !after.ok || sent < 200 || again < 0 {
		return
	}
	pct := 100 * float64(again) / float64(sent)
	r.Set("speed.network.resent_pct", pct)
	res := r.Grade(Health, "network.resent", "Packets sent a second time on the way to Cloudflare while timing", pct, 0.2, 5, "%")
	if res.Status != Pass {
		r.Note("%d of %d packets had to be sent again while timing: each holds one request up by about 200 ms, in the network between this server and Cloudflare", again, sent)
	}
}
