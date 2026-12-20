package search

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/settings"
)

// FuzzParseQuery: any query string from the internet is either refused as a
// validation error or becomes a query whose SQL builds, with every value
// passed as a parameter (never pasted into the SQL).
func FuzzParseQuery(f *testing.F) {
	for _, s := range []string{
		"", "lat=22.57&lng=88.36&radiusKm=10&sort=nearest", "bhk=bhk2,bhk3&flags=lift&rentMaxPaise=2000000",
		"rentMinPaise=-1", "areaMinSqft=2000&areaMaxSqft=900", "availableBy=2026-12-01", "placeId=loc:x&radiusKm=25",
		"category=pg&sharing=double&gender=female&meals=breakfast", "sort=rentLowToHigh&publishers=owner,broker",
		"lat=NaN&lng=Inf", "rentMaxPaise=1e40", "bhk=%00%27%3B--",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		v, err := url.ParseQuery(raw)
		if err != nil {
			return
		}
		q, err := ParseQuery(v, nil)
		if err != nil {
			if e := apperr.As(err); e == nil || e.Code != apperr.Validation {
				t.Fatalf("%q: refused with %v, want a validation error", raw, err)
			}
			return
		}
		sql, args := q.build(&settings.Snapshot{}, time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC), MaxCandidates)
		for _, a := range args {
			if s, ok := a.(string); ok && len(s) > 3 && strings.Contains(sql, s) {
				t.Fatalf("%q: the value %q was pasted into the SQL", raw, s)
			}
		}
		_ = q.key(1)
	})
}

// FuzzDecodeCursor: any cursor is decoded or refused, never a failure.
func FuzzDecodeCursor(f *testing.F) {
	f.Add("")
	f.Add(Cursor{Key: "snap:abc", Offset: 20}.Encode())
	f.Add("not-a-cursor")
	f.Fuzz(func(t *testing.T, s string) {
		c, err := DecodeCursor(s)
		if err == nil && c.Offset < 0 {
			t.Fatalf("%q: negative offset %d", s, c.Offset)
		}
	})
}
