package app_test

import (
	"cmp"
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
)

// seeded is one listing as the search read model holds it, kept here so
// every expected answer is worked out independently of the server's SQL.
type seeded struct {
	id, category, role, pincode string
	inCity, inLocality          bool
	distM                       float64 // from the Salt Lake centre
	rent                        *int64
	options                     []int64 // PG / hostel options with free beds
	deposit, moveIn             *int64
	area                        *int
	bhk, gender, furnishing     *string
	diet                        *string
	sharing, prefs, meals       []string
	flags                       []string
	ratingAvg                   float64 // two decimals, as stored
	ratingCount, strength       int
	photos                      int
	available                   *time.Time
	published, updated          time.Time
	notConfirmed                bool
}

const saltLakeLoc = "loc:01936b2f-0000-7000-8000-00000000a001"

func ptr[T any](v T) *T { return &v }

func pick[T any](r *rand.Rand, list []T) T { return list[r.IntN(len(list))] }

func some(r *rand.Rand, list []string, chance float64) []string {
	out := []string{}
	for _, v := range list {
		if r.Float64() < chance {
			out = append(out, v)
		}
	}
	return out
}

// seedSearch writes n Kolkata listings (two thirds in Salt Lake) and a few
// in another city straight into the search read model.
func seedSearch(t *testing.T, e *apptest.Env, n int) []seeded {
	t.Helper()
	r := rand.New(rand.NewPCG(7, 11))
	now := e.Clock.Now()
	flagPool := []string{"foodIncluded", "foodAvailable", "electricityIncluded", "maintenanceIncluded", "noBrokerage",
		"couplesAllowed", "petsAllowed", "access24h", "lift", "wifi", "carParking", "ac", "nearMetro"}
	var out []seeded
	for i := range n + 20 {
		s := seeded{id: uuid.NewString(), category: pick(r, []string{"flat", "flat", "house", "villa", "pg", "hostel", "roommate"}),
			role: pick(r, []string{"owner", "owner", "broker"}), inCity: i < n, pincode: "700091",
			// Distinct distances 31 m apart: no ties, and none on a radius edge.
			distM:       float64(100 + (i*137)%n*31),
			ratingAvg:   float64(300+r.IntN(201)) / 100,
			ratingCount: r.IntN(8), strength: r.IntN(101), photos: r.IntN(12),
			published: now.Add(-time.Duration(r.IntN(60*24)) * time.Hour), notConfirmed: r.IntN(10) == 0}
		s.updated = s.published.Add(time.Duration(r.IntN(24*5)) * time.Hour)
		s.inLocality = s.inCity && i%3 != 0
		if !s.inLocality {
			s.pincode = "700064"
		}
		shared := s.category == "pg" || s.category == "hostel" || s.category == "roommate"
		if s.category == "pg" || s.category == "hostel" {
			for range 1 + r.IntN(3) {
				s.options = append(s.options, int64(300000+r.IntN(30)*50000))
			}
			low := slices.Min(s.options)
			s.rent = &low
			s.sharing = some(r, []string{"single", "twoSharing", "threeSharing", "fourPlus"}, 0.4)
			s.meals = some(r, []string{"breakfast", "lunch", "dinner"}, 0.5)
			if r.IntN(4) > 0 {
				s.diet = ptr(pick(r, []string{"veg", "nonVeg", "both"}))
			}
		} else if r.IntN(20) > 0 {
			s.rent = ptr(int64(800000 + r.IntN(150)*50000))
		}
		if !shared && r.IntN(10) > 0 {
			s.bhk = ptr(pick(r, []string{"rk1", "bhk1", "bhk2", "bhk3", "bhk4"}))
		}
		if shared && r.IntN(5) > 0 {
			s.gender = ptr(pick(r, []string{"male", "female", "any"}))
		}
		if r.IntN(6) > 0 {
			s.furnishing = ptr(pick(r, []string{"furnished", "semiFurnished", "unfurnished"}))
		}
		if s.rent != nil && r.IntN(8) > 0 {
			s.deposit = ptr(*s.rent * int64(1+r.IntN(4)))
			s.moveIn = ptr(*s.deposit + *s.rent)
		}
		if r.IntN(8) > 0 {
			s.area = ptr(200 + r.IntN(2800))
		}
		if r.IntN(5) > 0 {
			s.available = ptr(now.AddDate(0, 0, r.IntN(90)).Truncate(24 * time.Hour))
		}
		s.prefs = some(r, []string{"family", "bachelorMen", "bachelorWomen", "students", "workingProfessionals", "couples"}, 0.35)
		s.flags = some(r, flagPool, 0.3)
		if s.sharing == nil {
			s.sharing = []string{}
		}
		if s.meals == nil {
			s.meals = []string{}
		}
		out = append(out, s)
	}
	ctx := context.Background()
	other := uuid.NewString()
	for _, s := range out {
		city, locality := "01936b2f-0000-7000-8000-00000000c001", any(nil)
		if !s.inCity {
			city = other
		}
		if s.inLocality {
			locality = "01936b2f-0000-7000-8000-00000000a001"
		}
		var available any
		if s.available != nil {
			available = s.available.Format("2006-01-02")
		}
		card, _ := json.Marshal(map[string]any{"name": "Home " + s.id[:8], "category": s.category, "publisherRole": s.role,
			"city": "Kolkata", "rentPaise": s.rent, "rentIsFrom": len(s.options) > 0, "lockedPhotoCount": 0})
		_, err := e.App.D.Pool.Exec(ctx, `INSERT INTO search.listing_search (listing_id, publisher_id, publisher_role, category,
				city_id, city, locality_id, pincode, location, location_exact, keywords, rent_paise, rent_is_from, option_rents,
				deposit_paise, move_in_paise, area_sqft, bhk, sharing, gender, preferences, furnishing, meals, diet, flags,
				rating_avg, rating_count, photo_count, strength_pct, available_from, published_at, updated_at, not_confirmed, card)
			VALUES ($1, gen_random_uuid(), $2, $3, $4, 'Kolkata', $5, $6,
				ST_Project(ST_SetSRID(ST_MakePoint(88.4106, 22.5867), 4326)::geography, $7::float8, radians($8::float8)), false, 'salt lake',
				$9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27::date, $28, $29, $30, $31)`,
			s.id, s.role, s.category, city, locality, s.pincode, s.distM, float64(len(s.id)*7%360),
			s.rent, len(s.options) > 0, nonNilInts(s.options), s.deposit, s.moveIn, s.area, s.bhk, s.sharing, s.gender, s.prefs,
			s.furnishing, s.meals, s.diet, s.flags, s.ratingAvg, s.ratingCount, s.photos, s.strength, available,
			s.published, s.updated, s.notConfirmed, card)
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func nonNilInts(v []int64) []int64 {
	if v == nil {
		return []int64{}
	}
	return v
}

func inRange(v *int64, lo, hi int64) bool { return v != nil && *v >= lo && *v <= hi }

func overlaps(have, want []string) bool {
	return slices.ContainsFunc(want, func(w string) bool { return slices.Contains(have, w) })
}

func containsAll(have, want []string) bool {
	return !slices.ContainsFunc(want, func(w string) bool { return !slices.Contains(have, w) })
}

// searchAll pages through every result and returns the IDs in order.
func searchAll(t *testing.T, c *apptest.Client, params url.Values) ([]string, int) {
	t.Helper()
	var ids []string
	total := -1
	cursor := ""
	for range 100 {
		p := url.Values{}
		for k, v := range params {
			p[k] = v
		}
		if cursor != "" {
			p.Set("cursor", cursor)
		}
		res := c.Do(http.MethodGet, "/listings/search?"+p.Encode(), nil, "").Must(t, http.StatusOK)
		if total < 0 {
			total = int(res.Body["total"].(float64))
		}
		for _, it := range res.Body["items"].([]any) {
			ids = append(ids, it.(map[string]any)["id"].(string))
		}
		next, _ := res.Body["nextCursor"].(string)
		if next == "" {
			return ids, total
		}
		cursor = next
	}
	t.Fatal("paging never ended")
	return nil, 0
}

// TestSearchAccuracy (section 21.4): every filter, radius and sort returns
// exactly the listings an independent check says it should, in the right
// order, with an exact total and no listing twice across pages.
func TestSearchAccuracy(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	e.Set(settings.RateSearch, 10000)
	e.Set(settings.RateScrape, 1000) // hundreds of result pages from one test device
	all := seedSearch(t, e, 360)
	guest := e.Client("/v1")
	cityID := "city:01936b2f-0000-7000-8000-00000000c001"

	type tc struct {
		name   string
		params url.Values
		want   func(s seeded) bool
	}
	q := func(kv ...string) url.Values {
		v := url.Values{}
		for i := 0; i+1 < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v
	}
	city := func(s seeded) bool { return s.inCity }
	// A radius covers everything inside the circle, whichever city it is filed under.
	near := func(km float64) func(s seeded) bool { return func(s seeded) bool { return s.distM <= km*1000 } }
	and := func(fs ...func(seeded) bool) func(seeded) bool {
		return func(s seeded) bool {
			for _, f := range fs {
				if !f(s) {
					return false
				}
			}
			return true
		}
	}
	shared := func(s seeded) bool { return s.category == "pg" || s.category == "hostel" || s.category == "roommate" }
	rent := func(lo, hi int64) func(s seeded) bool {
		return func(s seeded) bool {
			return inRange(s.rent, lo, hi) || slices.ContainsFunc(s.options, func(o int64) bool { return o >= lo && o <= hi })
		}
	}
	gender := func(g string) func(s seeded) bool {
		return func(s seeded) bool {
			return s.gender != nil && (*s.gender == g || *s.gender == "any") || s.gender == nil && !shared(s)
		}
	}
	diet := func(d string) func(s seeded) bool {
		return func(s seeded) bool { return s.diet != nil && (*s.diet == d || *s.diet == "both") }
	}
	is := func(p *string, vals ...string) bool { return p != nil && slices.Contains(vals, *p) }

	cases := []tc{
		{"whole city", q("placeId", cityID), city},
		{"locality 2 km", q("placeId", saltLakeLoc, "radiusKm", "2"), near(2)},
		{"locality 5 km", q("placeId", saltLakeLoc), near(5)},
		{"locality 10 km", q("placeId", saltLakeLoc, "radiusKm", "10"), near(10)},
		{"near me 25 km", q("lat", "22.5867", "lng", "88.4106", "radiusKm", "25"), func(s seeded) bool { return s.distM <= 25000 }},
		{"category", q("placeId", cityID, "category", "pg"), and(city, func(s seeded) bool { return s.category == "pg" })},
		{"rent range (any PG option counts)", q("placeId", cityID, "rentMinPaise", "500000", "rentMaxPaise", "1200000"), and(city, rent(500000, 1200000))},
		{"rent minimum only", q("placeId", cityID, "rentMinPaise", "4000000"), and(city, rent(4000000, 1<<62))},
		{"BHK any of", q("placeId", cityID, "bhk", "bhk2,bhk3"), and(city, func(s seeded) bool { return is(s.bhk, "bhk2", "bhk3") })},
		{"sharing overlap", q("placeId", cityID, "sharing", "single,fourPlus"), and(city, func(s seeded) bool { return overlaps(s.sharing, []string{"single", "fourPlus"}) })},
		{"furnishing", q("placeId", cityID, "furnishing", "furnished"), and(city, func(s seeded) bool { return is(s.furnishing, "furnished") })},
		{"who can stay", q("placeId", cityID, "preferences", "students,couples"), and(city, func(s seeded) bool { return overlaps(s.prefs, []string{"students", "couples"}) })},
		{"gender women", q("placeId", cityID, "gender", "female"), and(city, gender("female"))},
		{"gender any is no filter", q("placeId", cityID, "gender", "any"), city},
		{"publisher", q("placeId", cityID, "publishers", "broker"), and(city, func(s seeded) bool { return s.role == "broker" })},
		{"meals all of", q("placeId", cityID, "meals", "breakfast,dinner"), and(city, func(s seeded) bool { return containsAll(s.meals, []string{"breakfast", "dinner"}) })},
		{"diet veg", q("placeId", cityID, "diet", "veg"), and(city, diet("veg"))},
		{"one flag", q("placeId", cityID, "flags", "petsAllowed"), and(city, func(s seeded) bool { return slices.Contains(s.flags, "petsAllowed") })},
		{"flags all of", q("placeId", cityID, "flags", "lift,wifi"), and(city, func(s seeded) bool { return containsAll(s.flags, []string{"lift", "wifi"}) })},
		{"rated 4+", q("placeId", cityID, "flags", "rating4Plus"), and(city, func(s seeded) bool { return s.ratingCount >= 3 && s.ratingAvg >= 4 })},
		{"recently confirmed", q("placeId", cityID, "flags", "recentlyConfirmed"), and(city, func(s seeded) bool { return !s.notConfirmed })},
		{"move-in cost", q("placeId", cityID, "maxMoveInPaise", "3000000"), and(city, func(s seeded) bool { return inRange(s.moveIn, 0, 3000000) })},
		{"deposit", q("placeId", cityID, "maxDepositPaise", "2000000"), and(city, func(s seeded) bool { return inRange(s.deposit, 0, 2000000) })},
		{"area range", q("placeId", cityID, "areaMinSqft", "800", "areaMaxSqft", "1500"),
			and(city, func(s seeded) bool { return s.area != nil && *s.area >= 800 && *s.area <= 1500 })},
		{"available by a date", q("placeId", cityID, "availableBy", e.Clock.Now().AddDate(0, 0, 30).Format("2006-01-02")),
			and(city, func(s seeded) bool {
				return s.available != nil && !s.available.After(time.Date(e.Clock.Now().Year(), e.Clock.Now().Month(), e.Clock.Now().Day()+30, 0, 0, 0, 0, time.UTC))
			})},
		{"many filters together", q("placeId", saltLakeLoc, "radiusKm", "10", "category", "flat", "rentMaxPaise", "4000000",
			"furnishing", "furnished,semiFurnished", "flags", "noBrokerage"),
			and(near(10), func(s seeded) bool {
				return s.category == "flat" && rent(0, 4000000)(s) && is(s.furnishing, "furnished", "semiFurnished") && slices.Contains(s.flags, "noBrokerage")
			})},
		{"PG for women with food", q("placeId", cityID, "category", "pg", "gender", "female", "flags", "foodIncluded", "diet", "veg"),
			and(city, gender("female"), diet("veg"), func(s seeded) bool { return s.category == "pg" && slices.Contains(s.flags, "foodIncluded") })},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, total := searchAll(t, guest, c.params)
			var want []string
			for _, s := range all {
				if c.want(s) {
					want = append(want, s.id)
				}
			}
			if total != len(want) || len(got) != len(want) {
				t.Fatalf("total %d, returned %d, want %d", total, len(got), len(want))
			}
			seen := map[string]bool{}
			for _, id := range got {
				if seen[id] {
					t.Fatalf("%s twice across pages", id)
				}
				seen[id] = true
			}
			for _, id := range want {
				if !seen[id] {
					t.Fatalf("missing %s", id)
				}
			}
			if count := guest.Do(http.MethodGet, "/listings/search/count?"+c.params.Encode(), nil, "").Must(t, http.StatusOK); int(count.Body["total"].(float64)) != len(want) {
				t.Fatalf("count says %v, want %d", count.Body["total"], len(want))
			}
		})
	}
	if len(cases) < 20 {
		t.Fatal("too few cases")
	}

	// Sorts: missing values last, ties by listing ID (section 21.4 E).
	byID := func(a, b seeded) int { return strings.Compare(a.id, b.id) }
	nullsLast := func(a, b bool) int { // a, b: value missing
		switch {
		case a && !b:
			return 1
		case b && !a:
			return -1
		}
		return 0
	}
	num := func(get func(seeded) *int64, desc bool) func(a, b seeded) int {
		return func(a, b seeded) int {
			x, y := get(a), get(b)
			if c := nullsLast(x == nil, y == nil); c != 0 || x == nil {
				return cmp.Or(c, byID(a, b))
			}
			c := cmp.Compare(*x, *y)
			if desc {
				c = -c
			}
			return cmp.Or(c, byID(a, b))
		}
	}
	area := func(s seeded) *int64 {
		if s.area == nil {
			return nil
		}
		return ptr(int64(*s.area))
	}
	perSqft := func(desc bool) func(a, b seeded) int {
		return func(a, b seeded) int {
			okA, okB := a.rent != nil && a.area != nil && *a.area > 0, b.rent != nil && b.area != nil && *b.area > 0
			if c := nullsLast(!okA, !okB); c != 0 || !okA {
				return cmp.Or(c, byID(a, b))
			}
			c := cmp.Compare(*a.rent*int64(*b.area), *b.rent*int64(*a.area)) // exact: no division
			if desc {
				c = -c
			}
			return cmp.Or(c, byID(a, b))
		}
	}
	times := func(get func(seeded) time.Time, desc bool) func(a, b seeded) int {
		return func(a, b seeded) int {
			c := get(a).Compare(get(b))
			if desc {
				c = -c
			}
			return cmp.Or(c, byID(a, b))
		}
	}
	sorts := map[string]func(a, b seeded) int{
		"nearest":        func(a, b seeded) int { return cmp.Or(cmp.Compare(a.distM, b.distM), byID(a, b)) },
		"farthest":       func(a, b seeded) int { return cmp.Or(cmp.Compare(b.distM, a.distM), byID(a, b)) },
		"rentLowToHigh":  num(func(s seeded) *int64 { return s.rent }, false),
		"rentHighToLow":  num(func(s seeded) *int64 { return s.rent }, true),
		"depositLow":     num(func(s seeded) *int64 { return s.deposit }, false),
		"depositHigh":    num(func(s seeded) *int64 { return s.deposit }, true),
		"areaLargest":    num(area, true),
		"areaSmallest":   num(area, false),
		"rentPerSqftLow": perSqft(false), "rentPerSqftHigh": perSqft(true),
		"newest":          times(func(s seeded) time.Time { return s.published }, true),
		"oldest":          times(func(s seeded) time.Time { return s.published }, false),
		"recentlyUpdated": times(func(s seeded) time.Time { return s.updated }, true),
		"availableSoonest": func(a, b seeded) int {
			if c := nullsLast(a.available == nil, b.available == nil); c != 0 || a.available == nil {
				return cmp.Or(c, byID(a, b))
			}
			return cmp.Or(a.available.Compare(*b.available), byID(a, b))
		},
		"highestRated": func(a, b seeded) int {
			qa, qb := a.ratingCount >= 3, b.ratingCount >= 3
			if qa != qb {
				if qa {
					return -1
				}
				return 1
			}
			return cmp.Or(cmp.Compare(b.ratingAvg, a.ratingAvg), cmp.Compare(b.ratingCount, a.ratingCount), byID(a, b))
		},
		"mostReviewed": func(a, b seeded) int { return cmp.Or(cmp.Compare(b.ratingCount, a.ratingCount), byID(a, b)) },
		"mostComplete": func(a, b seeded) int {
			return cmp.Or(cmp.Compare(b.photos, a.photos), cmp.Compare(b.strength, a.strength), byID(a, b))
		},
	}
	for name, order := range sorts {
		t.Run("sort "+name, func(t *testing.T) {
			params := q("placeId", saltLakeLoc, "radiusKm", "5", "sort", name)
			got, _ := searchAll(t, guest, params)
			var want []seeded
			for _, s := range all {
				if near(5)(s) {
					want = append(want, s)
				}
			}
			slices.SortFunc(want, order)
			if len(got) != len(want) {
				t.Fatalf("returned %d, want %d", len(got), len(want))
			}
			for i := range want {
				if got[i] != want[i].id {
					t.Fatalf("position %d: got %s, want %s", i, got[i], want[i].id)
				}
			}
		})
	}
	// Every sort over a whole city (the city has a centre a rent sort does not
	// use: that used to fail with a server error).
	for name, order := range sorts {
		t.Run("city sort "+name, func(t *testing.T) {
			got, total := searchAll(t, guest, q("placeId", cityID, "sort", name))
			want := filter(all, city)
			if total != len(want) || len(got) != len(want) {
				t.Fatalf("returned %d of %d", len(got), len(want))
			}
			if name == "nearest" || name == "farthest" {
				return // measured from the city centre, not Salt Lake
			}
			slices.SortFunc(want, order)
			for i := range want {
				if got[i] != want[i].id {
					t.Fatalf("position %d: got %s, want %s", i, got[i], want[i].id)
				}
			}
		})
	}
	if len(sorts) != 17 {
		t.Fatalf("%d sorts checked; every sort but Best Match must be", len(sorts))
	}

	// Best Match returns the same set; bad requests are refused, never guessed.
	got, total := searchAll(t, guest, q("placeId", saltLakeLoc))
	if total != len(got) || total != len(filter(all, near(5))) {
		t.Fatalf("Best Match: %d of %d", len(got), len(filter(all, near(5))))
	}
	for _, bad := range []string{"radiusKm=3", "sort=cheapest", "category=castle", "bhk=bhk9", "rentMinPaise=-5",
		"rentMinPaise=900&rentMaxPaise=100", "areaMinSqft=2000&areaMaxSqft=900", "availableBy=2026-13-40", "availableBy=tomorrow",
		"lat=51.5&lng=-0.12", "placeId=loc:nowhere", "areaMinSqft=abc", "flags=jacuzzi",
		"cursor=not-a-cursor"} {
		if r := guest.Do(http.MethodGet, "/listings/search?"+bad, nil, ""); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("%s: %s", bad, r.Raw)
		}
	}
}

func filter(all []seeded, f func(seeded) bool) []seeded {
	var out []seeded
	for _, s := range all {
		if f(s) {
			out = append(out, s)
		}
	}
	return out
}

// TestBestMatchRanking (section 21.4 D): with distance, quality and budget
// equal, the exact locality ranks first, then the same PIN code; a recent
// "still available" confirmation counts as fresh; "not confirmed recently"
// lowers a listing.
func TestBestMatchRanking(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	ctx := context.Background()
	now := e.Clock.Now()
	old := now.AddDate(0, 0, -25) // last meaningful update for all of them
	type row struct {
		name, pincode, keywords  string
		inLocality, notConfirmed bool
		confirmed                *time.Time
	}
	rows := []row{
		{name: "C other PIN, stale", pincode: "700064", keywords: "garia"},
		{name: "E exact locality, not confirmed", pincode: "700091", keywords: "garia", inLocality: true, notConfirmed: true},
		{name: "D other PIN, confirmed today", pincode: "700064", keywords: "garia", confirmed: &now},
		{name: "B same PIN code", pincode: "700091", keywords: "garia"},
		{name: "A exact locality", pincode: "700091", keywords: "garia", inLocality: true},
	}
	ids := map[string]string{}
	for _, r := range rows {
		id := uuid.NewString()
		ids[id] = r.name
		var locality any
		if r.inLocality {
			locality = "01936b2f-0000-7000-8000-00000000a001"
		}
		if _, err := e.App.D.Pool.Exec(ctx, `INSERT INTO search.listing_search (listing_id, publisher_id, publisher_role, category,
				city_id, city, locality_id, pincode, location, location_exact, keywords, rent_paise, strength_pct, published_at,
				updated_at, confirmed_at, not_confirmed, card)
			VALUES ($1, gen_random_uuid(), 'owner', 'flat', '01936b2f-0000-7000-8000-00000000c001', 'Kolkata', $2, $3,
				ST_SetSRID(ST_MakePoint(88.4106, 22.5867), 4326)::geography, false, $4, 1500000, 80, $5, $5, $6, $7,
				jsonb_build_object('name', $8::text, 'category', 'flat'))`,
			id, locality, r.pincode, r.keywords, old, r.confirmed, r.notConfirmed, r.name); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := searchAll(t, e.Client("/v1"), url.Values{"placeId": {saltLakeLoc}})
	var order []string
	for _, id := range got {
		order = append(order, ids[id])
	}
	want := []string{"A exact locality", "B same PIN code", "D other PIN, confirmed today", "E exact locality, not confirmed", "C other PIN, stale"}
	if !slices.Equal(order, want) {
		t.Fatalf("Best Match order:\n got %q\nwant %q", order, want)
	}

	// Confirming a live listing reaches search at once.
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	e.Advance(3 * time.Hour)
	owner.Do(http.MethodPost, "/me/listings/"+id+"/confirm-available", nil, "").Must(t, http.StatusOK)
	var confirmed time.Time
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT confirmed_at FROM search.listing_search WHERE listing_id = $1`, id).Scan(&confirmed); err != nil {
		t.Fatal(err)
	}
	if !confirmed.Equal(e.Clock.Now()) {
		t.Fatalf("search confirmed_at %v, want %v", confirmed, e.Clock.Now())
	}
}
