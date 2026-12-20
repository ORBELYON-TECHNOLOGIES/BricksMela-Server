package search

import (
	"net/url"
	"strconv"
	"testing"
	"time"

	"bricksmela/backend/internal/platform/settings"
)

// A typical filtered Near me search, as the app sends it.
const benchQuery = "lat=22.57&lng=88.36&radiusKm=10&category=flat&bhk=bhk2,bhk3&furnishing=furnished,semiFurnished" +
	"&rentMinPaise=1000000&rentMaxPaise=2500000&flags=lift,petsAllowed,rating4Plus&publishers=owner&availableBy=2026-12-31"

func benchParsed(b *testing.B) *Query {
	b.Helper()
	v, err := url.ParseQuery(benchQuery)
	if err != nil {
		b.Fatal(err)
	}
	q, err := ParseQuery(v, nil)
	if err != nil {
		b.Fatal(err)
	}
	return q
}

func BenchmarkParseQuery(b *testing.B) {
	v, err := url.ParseQuery(benchQuery)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParseQuery(v, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkBuild is the candidate SQL of one search (Best Match).
func BenchmarkBuild(b *testing.B) {
	q := benchParsed(b)
	st := &settings.Snapshot{}
	now := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	b.ReportAllocs()
	for b.Loop() {
		_, _ = q.build(st, now, MaxCandidates+50)
	}
}

// BenchmarkKey is the snapshot cache key every search and count computes.
func BenchmarkKey(b *testing.B) {
	q := benchParsed(b)
	b.ReportAllocs()
	for b.Loop() {
		_ = q.key(42)
	}
}

func BenchmarkCollapse(b *testing.B) {
	cands := make([]candidate, MaxCandidates+50)
	for i := range cands {
		cands[i].id = "01936b2f-0000-7000-8000-" + strconv.Itoa(100000000000+i)
		if i%10 == 0 {
			g := "g" + strconv.Itoa(i/40)
			cands[i].group = &g
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = collapse(cands)
	}
}

func BenchmarkCursor(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		s := Cursor{Key: "snap:0123456789abcdef0123456789abcdef", Offset: 40}.Encode()
		if _, err := DecodeCursor(s); err != nil {
			b.Fatal(err)
		}
	}
}
