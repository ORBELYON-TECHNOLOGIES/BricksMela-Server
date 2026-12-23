package billing

import (
	"testing"
	"time"

	"bricksmela/backend/internal/platform/ist"
)

// TestFirstRenewal covers when the first renewal of an auto-renew plan is
// debited: on the last day of the period the purchase pays for, never late
// in the evening, and after the days of a plan that is already running.
func TestFirstRenewal(t *testing.T) {
	at := func(day, hour, minute int) time.Time {
		return time.Date(2027, time.March, day, hour, minute, 0, 0, ist.Zone)
	}
	running := ist.PlanEnd(at(1, 9, 0), 20) // ends 11:59:59 pm on 21 March
	ended := at(4, 23, 59)
	for name, c := range map[string]struct {
		now        time.Time
		runningEnd *time.Time
		days       int
		want       time.Time
	}{
		"morning purchase: same time on the last day": {at(5, 10, 30), nil, 7, at(12, 10, 30)},
		"evening purchase: noon on the last day":      {at(5, 23, 58), nil, 7, at(12, 12, 0)},
		"first minute of the day":                     {at(5, 0, 0), nil, 30, time.Date(2027, time.April, 4, 0, 0, 0, 0, ist.Zone)},
		"a plan is running: after its days":           {at(5, 10, 30), &running, 7, at(28, 10, 30)},
		"a plan that ended does not move the renewal": {at(5, 10, 30), &ended, 7, at(12, 10, 30)},
		"evening purchase while a plan is running":    {at(5, 18, 0), &running, 7, at(28, 12, 0)},
	} {
		got := firstRenewal(c.now, c.runningEnd, c.days)
		if !got.Equal(c.want) {
			t.Errorf("%s: first renewal %s, want %s", name, got.In(ist.Zone).Format(time.DateTime), c.want.Format(time.DateTime))
		}
		// Always on the plan's last day, with the rest of the day to spare.
		end := ist.PlanEnd(c.now, c.days)
		if c.runningEnd != nil && c.runningEnd.After(c.now) {
			end = ist.Extend(*c.runningEnd, c.days)
		}
		if spare := end.Sub(got); spare < 11*time.Hour || spare >= 24*time.Hour {
			t.Errorf("%s: debit %s before the plan ends", name, spare)
		}
	}
}
