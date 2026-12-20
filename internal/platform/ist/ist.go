// Package ist is Indian Standard Time arithmetic (section 4.1). All stored
// instants are UTC; IST is a fixed +05:30 with no daylight saving. Daily
// limits reset at midnight IST; plans end at 11:59:59 pm IST on their last day.
package ist

import "time"

// Zone is IST as a fixed zone, so no tzdata is needed in the container.
var Zone = time.FixedZone("IST", 5*3600+30*60)

// Date is the IST calendar date of t at midnight IST.
func Date(t time.Time) time.Time {
	l := t.In(Zone)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, Zone)
}

// DayKey is "2006-01-02" for t's IST date, used in daily counter keys.
func DayKey(t time.Time) string { return t.In(Zone).Format(time.DateOnly) }

// NextMidnight is the instant the IST day containing t ends.
func NextMidnight(t time.Time) time.Time { return Date(t).AddDate(0, 0, 1) }

// PlanEnd is 11:59:59 pm IST on the last day of a plan of the given days that
// starts at start: a 7-day plan started at 10 am on 1 November ends at
// 11:59:59 pm on 8 November (BR-14).
func PlanEnd(start time.Time, days int) time.Time {
	return Date(start).AddDate(0, 0, days+1).Add(-time.Second).UTC()
}

// Extend adds days to an existing end (stacked purchases, section 4.1): the new
// end is 11:59:59 pm IST, days later.
func Extend(end time.Time, days int) time.Time {
	return Date(end).AddDate(0, 0, days+1).Add(-time.Second).UTC()
}

// FinancialYear is the Indian financial year label for t, e.g. "2026-27".
func FinancialYear(t time.Time) string {
	l := t.In(Zone)
	y := l.Year()
	if l.Month() < time.April {
		y--
	}
	return time.Date(y, 1, 1, 0, 0, 0, 0, Zone).Format("2006") + "-" + time.Date(y+1, 1, 1, 0, 0, 0, 0, Zone).Format("06")
}
