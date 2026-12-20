package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/search"
)

// TestSavedSearchMatchingIsExact (ALERT-01): when a listing goes live, every
// saved search around it is checked in batches of 500 in one statement each.
// For 600 random saved searches (places, radii and filters), the batched
// answer must equal running each saved search's own query.
func TestSavedSearchMatchingIsExact(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	ctx := context.Background()
	signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	tenant := userID(t, e, "tina@example.com")
	const listing = "01936b2f-0000-7000-8000-0000000f0001"
	if _, err := e.App.D.Pool.Exec(ctx, `INSERT INTO search.listing_search (listing_id, publisher_id, publisher_role, category,
			city_id, city, locality_id, pincode, location, location_exact, keywords, rent_paise, deposit_paise, move_in_paise, area_sqft, bhk,
			preferences, furnishing, flags, available_from, published_at, updated_at, card)
		VALUES ($1, gen_random_uuid(), 'owner', 'flat', '01936b2f-0000-7000-8000-00000000c001', 'Kolkata', '01936b2f-0000-7000-8000-00000000a001',
			'700091', ST_SetSRID(ST_MakePoint(88.4150, 22.5890), 4326)::geography, true, 'salt lake', 1500000, 3000000, 4500000, 950, 'bhk2',
			ARRAY['family'], 'semiFurnished', ARRAY['lift', 'petsAllowed'], current_date + 5, now(), now(), '{"name": "x"}')`, listing); err != nil {
		t.Fatal(err)
	}
	dict := e.App.Locations.Dict()
	day := func(n int) string { return e.Clock.Now().AddDate(0, 0, n).Format(time.DateOnly) }
	choices := [][]string{
		{"category=flat", "category=pg", "category=house"},
		{"rentMaxPaise=1500000", "rentMaxPaise=1499999", "rentMaxPaise=2000000", "rentMaxPaise=1000000"},
		{"rentMinPaise=1500000", "rentMinPaise=1500001", "rentMinPaise=500000"},
		{"bhk=bhk2", "bhk=bhk1,bhk3", "bhk=bhk2,bhk3"},
		{"furnishing=semiFurnished", "furnishing=furnished"},
		{"flags=lift", "flags=petsAllowed,lift", "flags=smokingAllowed"},
		{"publishers=owner", "publishers=broker"},
		{"maxDepositPaise=3000000", "maxDepositPaise=2999999"},
		{"areaMinSqft=950", "areaMinSqft=951", "areaMaxSqft=950", "areaMaxSqft=949"},
		{"availableBy=" + day(5), "availableBy=" + day(4), "availableBy=" + day(30)},
		{"preferences=family", "preferences=bachelorMen"},
	}
	places := []string{"placeId=city:01936b2f-0000-7000-8000-00000000c001", "placeId=pin:700091",
		"placeId=loc:01936b2f-0000-7000-8000-00000000a001&radiusKm=2", "placeId=loc:01936b2f-0000-7000-8000-00000000a001&radiusKm=5",
		"placeId=loc:01936b2f-0000-7000-8000-00000000a001&radiusKm=25"}
	r := rand.New(rand.NewPCG(7, 11))
	want := map[string]bool{}
	var all []string
	for i := range 600 {
		params := []string{places[r.IntN(len(places))]}
		for _, group := range choices {
			if r.IntN(4) == 0 {
				params = append(params, group[r.IntN(len(group))])
			}
		}
		v, _ := url.ParseQuery(strings.Join(params, "&"))
		q, err := search.ParseQuery(v, dict)
		if err != nil {
			continue // e.g. a minimum above the maximum: refused, never saved
		}
		// The oracle: does this saved search's own query return the listing?
		sql, args := q.CandidateSQL(e.App.D.S(), e.Clock.Now())
		var hit bool
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM (`+sql+`) c WHERE c.listing_id = '`+listing+`')`, args...).
			Scan(&hit); err != nil {
			t.Fatal(err)
		}
		saved, _ := json.Marshal(search.SavedQuery{Place: q.Place, RadiusKm: q.RadiusKm, Filters: q.Filters})
		id := fmt.Sprintf("01936b2f-0000-7000-8000-%012d", i)
		cityID, centred := "", q.Place.Kind != "city"
		if !centred {
			cityID = q.Place.CityID
		}
		if _, err := e.App.D.Pool.Exec(ctx, `INSERT INTO search.saved_searches (id, user_id, query, city_id, centre, radius_km, created_at)
			VALUES ($1, $2, $3, nullif($4, '')::uuid, CASE WHEN $5 THEN ST_SetSRID(ST_MakePoint($6, $7), 4326)::geography END, $8, now())`,
			id, tenant, saved, cityID, centred, q.Place.Lng, q.Place.Lat, q.RadiusKm); err != nil {
			t.Fatal(err)
		}
		all = append(all, id)
		if hit {
			want[id] = true
		}
	}
	if len(all) < 500 || len(want) < 20 || len(want) > len(all)-20 {
		t.Fatalf("%d of %d saved searches match: not a real check", len(want), len(all))
	}
	start := time.Now()
	got, err := e.App.Search.MatchSaved(ctx, listing)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("matched %d of %d saved searches in %s", len(got), len(all), time.Since(start).Round(time.Millisecond))
	gotIDs := map[string]bool{}
	for _, m := range got {
		id, user, _ := strings.Cut(m, "|")
		if user != tenant {
			t.Fatalf("match %q for another user", m)
		}
		gotIDs[id] = true
	}
	for _, id := range all {
		if want[id] != gotIDs[id] {
			t.Fatalf("saved search %s: batched match %v, its own query %v", id, gotIDs[id], want[id])
		}
	}
	// A listing that left search matches nothing.
	if _, err := e.App.D.Pool.Exec(ctx, `DELETE FROM search.listing_search WHERE listing_id = $1`, listing); err != nil {
		t.Fatal(err)
	}
	if got, err := e.App.Search.MatchSaved(ctx, listing); err != nil || len(got) != 0 {
		t.Fatalf("after leaving search: %v %v", got, err)
	}
}
