package app_test

import (
	"context"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/search"
)

// TestPrecomputedSearchIsExact: search uses values stored per listing
// (migration 00007: lowest and highest rent, quality, freshness date) instead
// of computing them per row. On 15,000 varied listings, every search must
// return exactly what the original per-row SQL returns, in the same order.
func TestPrecomputedSearchIsExact(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := e.App.D.Pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	exec(`SELECT setseed(0.42)`)
	exec(`INSERT INTO search.listing_search (listing_id, publisher_id, publisher_role, category, city_id, city, locality_id, pincode,
			location, location_exact, keywords, rent_paise, rent_is_from, option_rents, deposit_paise, move_in_paise, area_sqft, bhk,
			sharing, gender, preferences, furnishing, meals, diet, flags, rating_avg, rating_count, photo_count, strength_pct,
			available_from, published_at, updated_at, confirmed_at, not_confirmed, duplicate_group, card, state_id)
		SELECT gen_random_uuid(), gen_random_uuid(), 'owner', (ARRAY['flat','house','pg','hostel'])[1 + i % 4],
			CASE WHEN i % 5 = 0 THEN NULL ELSE '01936b2f-0000-7000-8000-00000000c001'::uuid END, 'Kolkata',
			CASE WHEN i % 3 = 0 THEN '01936b2f-0000-7000-8000-00000000a001'::uuid END, (ARRAY['700091','700064'])[1 + i % 2],
			ST_Project(ST_SetSRID(ST_MakePoint(88.4106, 22.5867), 4326)::geography, random() * 30000, radians(random() * 360)),
			false, 'salt lake', CASE WHEN i % 23 = 0 THEN NULL ELSE 500000 + (random() * 5000000)::bigint END, i % 4 >= 2,
			CASE WHEN i % 4 >= 2 THEN ARRAY[(300000 + random() * 2000000)::bigint, (300000 + random() * 2000000)::bigint] ELSE '{}' END,
			NULL, NULL, 300 + (random() * 2000)::int, (ARRAY['bhk1','bhk2','bhk3'])[1 + i % 3], '{}', NULL, '{}', NULL, '{}', NULL,
			ARRAY['lift'], round((3 + random() * 2)::numeric, 2), (random() * 8)::int, (random() * 12)::int, (random() * 100)::int, NULL,
			now() - random() * interval '90 days', now() - random() * interval '60 days',
			CASE WHEN random() < 0.4 THEN now() - random() * interval '20 days' END, random() < 0.1,
			CASE WHEN i % 97 = 0 THEN ('00000000-0000-4000-8000-' || lpad((i % 7)::text, 12, '0'))::uuid END, '{"name": "x"}'::jsonb,
			CASE WHEN i % 7 = 0 THEN 'state:odisha' ELSE 'state:west-bengal' END
		FROM generate_series(1, 15000) i`)
	exec(`UPDATE search.listing_search s SET city_dist_m = ST_Distance(s.location, c.centre, false)
		FROM catalog.cities c WHERE c.id = s.city_id`)
	exec(`ANALYZE search.listing_search`)
	dict := e.App.Locations.Dict()

	// The original per-row SQL, rebuilt from the stored values' definitions.
	prefilter := regexp.MustCompile(`rent_low <= \$\d+ AND rent_high >= \$\d+ AND `)
	storedDist := regexp.MustCompile(`coalesce\(city_dist_m, (ST_Distance\(location, ST_SetSRID\(ST_MakePoint\(\$\d+, \$\d+\), 4326\)::geography, false\))\)`)
	original := func(sql string) string {
		sql = prefilter.ReplaceAllLiteralString(sql, "")
		sql = storedDist.ReplaceAllString(sql, "$1")
		sql = strings.ReplaceAll(sql, "cardinality(option_rents) > 0 AND ", "")
		sql = strings.ReplaceAll(sql, "quality_score",
			"(strength_pct::float8 / 100 * 0.7 + CASE WHEN rating_count >= 3 THEN rating_avg::float8 / 5 ELSE 0 END * 0.3)")
		return strings.ReplaceAll(sql, "fresh_at)", "greatest(updated_at, confirmed_at))")
	}
	ids := func(sql string, args []any) []string {
		t.Helper()
		rows, err := e.App.D.Pool.Query(ctx, sql, args...)
		if err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id string
			var group *string
			if err := rows.Scan(&id, &group); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		return out
	}
	city := "city:01936b2f-0000-7000-8000-00000000c001"
	// Bounds equal to real rents and option rents: the edges must match too.
	var rent, option int64
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT (SELECT rent_paise FROM search.listing_search WHERE state_id = 'state:west-bengal' AND rent_paise IS NOT NULL
			AND cardinality(option_rents) = 0 ORDER BY listing_id LIMIT 1), (SELECT option_rents[2] FROM search.listing_search
			WHERE state_id = 'state:west-bengal' AND cardinality(option_rents) = 2 AND option_rents[2] < rent_paise ORDER BY listing_id LIMIT 1)`).Scan(&rent, &option); err != nil {
		t.Fatal(err)
	}
	edges := []string{
		"placeId=state:west-bengal&rentMaxPaise=" + strconv.FormatInt(rent, 10),
		"placeId=state:west-bengal&rentMinPaise=" + strconv.FormatInt(rent, 10),
		"placeId=state:west-bengal&rentMaxPaise=" + strconv.FormatInt(option, 10),
		"placeId=state:west-bengal&rentMinPaise=" + strconv.FormatInt(option, 10) + "&rentMaxPaise=" + strconv.FormatInt(option, 10),
	}
	queries := []string{
		"placeId=" + city,
		"placeId=" + city + "&rentMaxPaise=2000000",
		"placeId=" + city + "&rentMinPaise=1500000&rentMaxPaise=2500000",
		"placeId=" + saltLakeLoc + "&radiusKm=10",
		"placeId=" + saltLakeLoc + "&radiusKm=25&rentMaxPaise=1000000",
		"placeId=state:west-bengal",
		"placeId=state:west-bengal&rentMaxPaise=800000",
		"placeId=state:odisha&category=pg&rentMinPaise=500000&rentMaxPaise=900000",
		"placeId=state:west-bengal&sort=rentLowToHigh",
		"placeId=" + city + "&sort=rentLowToHigh&rentMaxPaise=3000000",
		"placeId=" + city + "&sort=newest",
		"placeId=" + city + "&sort=nearest",
		"placeId=" + city + "&sort=farthest&rentMaxPaise=3000000",
	}
	queries = append(queries, edges...)
	check := func(label string) {
		t.Helper()
		for _, params := range queries {
			v, _ := url.ParseQuery(params)
			sq, err := search.ParseQuery(v, dict)
			if err != nil {
				t.Fatal(err)
			}
			sql, args := sq.CandidateSQL(e.App.D.S(), e.Clock.Now())
			now, before := ids(sql, args), ids(original(sql), args)
			if len(before) < 1 || len(before) < 50 && !slices.Contains(edges, params) {
				t.Fatalf("%s %q: too few results to be a real check (%d)", label, params, len(before))
			}
			if !slices.Equal(now, before) {
				t.Fatalf("%s %q: results differ from the original SQL (%d and %d rows)", label, params, len(now), len(before))
			}
		}
	}
	check("starter weights")
	e.Set(settings.WeightFreshness, 60)
	e.Set(settings.WeightQuality, 40)
	check("freshness and quality weighted")
}
