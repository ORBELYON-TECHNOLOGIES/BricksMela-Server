package search

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/platform/apperr"
)

func TestParseQueryRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		query, field string
	}{
		"latitude outside India": {"lat=51.5&lng=0.1", "lat"},
		"half a location":        {"lat=22.5", "lat"},
		"radius not offered":     {"radiusKm=7", "radiusKm"},
		"radius not a number":    {"radiusKm=five", "radiusKm"},
		"unknown sort":           {"sort=cheapest", "sort"},
		"distance without place": {"sort=nearest", "sort"},
		"unknown category":       {"category=castle", "category"},
		"one bad in a list":      {"bhk=bhk2,bhk9", "bhk"},
		"negative rent":          {"rentMinPaise=-1", "rentMinPaise"},
		"rent too large":         {"rentMaxPaise=99999999999999", "rentMaxPaise"},
		"rent range reversed":    {"rentMinPaise=2000000&rentMaxPaise=1000000", "rentMinPaise"},
		"area not a number":      {"areaMinSqft=big", "areaMinSqft"},
		"area too large":         {"areaMaxSqft=2000000", "areaMaxSqft"},
	} {
		v, _ := url.ParseQuery(c.query)
		_, err := ParseQuery(v, nil)
		e := apperr.As(err)
		if e == nil || e.Fields[c.field] == "" {
			t.Errorf("%s: want a %s error, got %v", name, c.field, err)
		}
	}
}

func TestParseQueryValues(t *testing.T) {
	v, _ := url.ParseQuery("lat=22.57&lng=88.36&radiusKm=10&sort=nearest&bhk=bhk2,%20bhk3,bhk2&flags=lift&rentMaxPaise=2000000&areaMinSqft=500")
	q, err := ParseQuery(v, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !q.NearMe || q.RadiusKm != 10 || q.Sort != "nearest" || len(q.Filters.BHK) != 2 || q.Filters.BHK[1] != "bhk3" ||
		*q.Filters.RentMaxPaise != 2000000 || *q.Filters.AreaMinSqft != 500 || len(q.Filters.Flags) != 1 {
		t.Fatalf("parsed %+v", q)
	}
	// Every search needs a place or Near me (never all of India at once).
	if _, err := ParseQuery(url.Values{}, nil); apperr.As(err) == nil || apperr.As(err).Fields["placeId"] == "" {
		t.Fatalf("no place: %v", err)
	}
}

// A state search reads the state's rows by state_id: no radius, no centre,
// every row equally relevant.
func TestStateQuery(t *testing.T) {
	q := &Query{Place: &catalog.Place{ID: "state:west-bengal", Kind: "state", Name: "West Bengal", State: "West Bengal"},
		PlaceID: "state:west-bengal", RadiusKm: DefaultRadiusKm, Sort: "newest"}
	sql, args := q.build(nil, time.Now(), 10)
	if !strings.Contains(sql, "state_id = $1") || strings.Contains(sql, "ST_DWithin") || strings.Contains(sql, "ST_Distance") ||
		args[0] != "state:west-bengal" {
		t.Fatalf("sql %s args %v", sql, args)
	}
	if q.radiusApplies() || q.cityKey() != "" {
		t.Fatal("a state is searched whole, under the all-India version")
	}
}

// A PIN code without a known position is searched by its number, never
// across all of India.
func TestPincodeWithoutPosition(t *testing.T) {
	pin := "110001"
	q := &Query{Place: &catalog.Place{ID: "pin:110001", Kind: "pincode", Pincode: &pin}, PlaceID: "pin:110001",
		RadiusKm: DefaultRadiusKm, Sort: "newest"}
	sql, args := q.build(nil, time.Now(), 10)
	if !strings.Contains(sql, "pincode = $") || strings.Contains(sql, "ST_DWithin") || args[len(args)-1] != "110001" {
		t.Fatalf("sql %s args %v", sql, args)
	}
	q.Place.Lat, q.Place.Lng = 28.63, 77.22
	if sql, _ := q.build(nil, time.Now(), 10); !strings.Contains(sql, "ST_DWithin") || strings.Contains(sql, "pincode = $") {
		t.Fatalf("with a position: %s", sql)
	}
}

func TestKeywordsIncludeNearbyPlaces(t *testing.T) {
	c := &domain.Content{Keyword: "Salt Lake", Name: "Lake View", Aliases: []string{"Bidhannagar"},
		Nearby: []domain.NearbyPlace{{Name: "Salt Lake Stadium Metro", Category: "metro", Band: "km05to1"}}}
	k := keywords(c)
	for _, want := range []string{"salt lake", "lake view", "bidhannagar", "salt lake stadium metro"} {
		if !strings.Contains(k, want) {
			t.Errorf("keywords %q lack %q", k, want)
		}
	}
}
