package app_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/loadtest"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/search"
)

// TestPerformance measures server time (the Server-Timing header, as section
// 22 defines it) at 1 lakh live listings. It runs only with BM_PERF=1:
//
//	BM_PERF=1 go test ./internal/app -run Performance -v -timeout 30m
func TestPerformance(t *testing.T) {
	if os.Getenv("BM_PERF") == "" {
		t.Skip("set BM_PERF=1 to run the performance measurement")
	}
	e := apptest.New(t)
	ctx := context.Background()
	start := time.Now()
	seedListings(t, e, 100_000)
	t.Logf("seeded 1 lakh listings in %s", time.Since(start).Round(time.Second))
	// Production autovacuum keeps the visibility map current; do the same
	// for the freshly seeded table. A vacuum racing the end of the load can
	// leave pages unmarked, so it repeats until the table is all-visible,
	// the steady state autovacuum keeps (index-only scans depend on it).
	for try := 0; ; try++ {
		if _, err := e.App.D.Pool.Exec(ctx, `VACUUM ANALYZE search.listing_search`); err != nil {
			t.Fatal(err)
		}
		var pages, visible int
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT relpages, relallvisible FROM pg_class WHERE oid = 'search.listing_search'::regclass`).
			Scan(&pages, &visible); err != nil {
			t.Fatal(err)
		}
		if visible*100 >= pages*95 {
			t.Logf("visibility map: %d of %d pages all-visible", visible, pages)
			break
		}
		if try == 20 {
			t.Fatalf("vacuum left %d of %d pages all-visible", visible, pages)
		}
		time.Sleep(250 * time.Millisecond)
	}
	if err := e.App.Locations.Load(ctx); err != nil {
		t.Fatal(err)
	}
	dict := e.App.Locations.Dict()
	t.Logf("dictionary: %d places", dict.Size())

	explain(t, e, dict, "placeId=loc:"+localityID(0, 0)+"&radiusKm=5")
	explain(t, e, dict, "placeId=city:"+cityID(0))
	explain(t, e, dict, "placeId=loc:"+localityID(1, 3)+"&category=pg&rentMaxPaise=1500000&flags=foodIncluded&sort=rentLowToHigh")
	explain(t, e, dict, "placeId=state:west-bengal&rentMaxPaise=2000000")
	explain(t, e, dict, "placeId=state:west-bengal&bhk=bhk2&rentMaxPaise=2000000")

	r := rand.New(rand.NewPCG(1, 2))
	loc := func() string { return "loc:" + localityID(r.IntN(20), r.IntN(50)) }
	sorts := []string{"bestMatch", "nearest", "rentLowToHigh", "newest", "highestRated"}
	var ids []string
	rows, _ := e.App.D.Pool.Query(ctx, `SELECT listing_id::text FROM search.listing_search ORDER BY random() LIMIT 2000`)
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		ids = append(ids, id)
	}
	rows.Close()

	// The far tail needs many samples: BM_PERF_TAIL=100000 measures only
	// these three requests, that many times each, and ends the run.
	if n, _ := strconv.Atoi(os.Getenv("BM_PERF_TAIL")); n > 0 {
		measure(t, e, "tail: listing details, free preview", n, func() string { return "/listings/" + ids[r.IntN(len(ids))] })
		measure(t, e, "tail: search first page, locality, Best Match", n, func() string {
			return "/listings/search?placeId=" + loc() + "&radiusKm=5&rentMaxPaise=" + strconv.Itoa(1_000_000+r.IntN(5_000_000))
		})
		measure(t, e, "tail: suggestions (in-memory dictionary)", n, func() string {
			return "/locations/suggest?q=" + url.QueryEscape([]string{"sec", "lake", "nagar", "colony", "70009"}[r.IntN(5)])
		})
		return
	}
	measure(t, e, "suggestions (in-memory dictionary)", 3000, func() string {
		return "/locations/suggest?q=" + url.QueryEscape([]string{"sec", "lake", "nagar", "colony", "70009"}[r.IntN(5)])
	})
	measure(t, e, "app config (memory)", 3000, func() string { return "/config" })
	measure(t, e, "search first page, locality, Best Match (database)", 1500, func() string {
		return "/listings/search?placeId=" + loc() + "&radiusKm=5&rentMaxPaise=" + strconv.Itoa(1_000_000+r.IntN(5_000_000))
	})
	measure(t, e, "search first page, locality, simple sorts (database)", 1500, func() string {
		return "/listings/search?placeId=" + loc() + "&sort=" + sorts[1+r.IntN(4)] + "&rentMaxPaise=" + strconv.Itoa(1_000_000+r.IntN(5_000_000))
	})
	measure(t, e, "search first page, whole city, Best Match (database)", 600, func() string {
		return "/listings/search?placeId=city:" + cityID(r.IntN(20)) + "&rentMaxPaise=" + strconv.Itoa(1_000_000+r.IntN(5_000_000))
	})
	measure(t, e, "search first page, whole state, Best Match (database)", 600, func() string {
		return "/listings/search?placeId=" + perfStates[r.IntN(len(perfStates))] + "&rentMaxPaise=" + strconv.Itoa(1_000_000+r.IntN(5_000_000))
	})
	// Next pages come from the ranked snapshot.
	next := snapshotCursors(t, e, 400)
	i := 0
	var mu sync.Mutex
	measure(t, e, "search next page (snapshot)", len(next), func() string {
		mu.Lock()
		defer mu.Unlock()
		p := next[i%len(next)]
		i++
		return p
	})
	measure(t, e, "live count (database)", 1500, func() string {
		return "/listings/search/count?placeId=" + loc() + "&bhk=bhk2&rentMaxPaise=" + strconv.Itoa(1_000_000+r.IntN(5_000_000))
	})
	measure(t, e, "listing details, free preview", 3000, func() string { return "/listings/" + ids[r.IntN(len(ids))] })

	// An open-loop run of the realistic mix at a fixed arrival rate, the
	// same tool as cmd/loadtest on a test server: BM_LOAD_RATE=400.
	if rate, _ := strconv.Atoi(os.Getenv("BM_LOAD_RATE")); rate > 0 {
		e.Set(settings.RateScrape, 1000)
		e.Set(settings.RateSearch, 10000)
		e.Set(settings.RateSuggest, 10000)
		e.Set(settings.RateDetails, 10000)
		report, err := loadtest.Run(ctx, loadtest.Config{BaseURL: e.Server.URL + "/v1", Rate: rate, Duration: 60 * time.Second,
			Warmup: 10 * time.Second, Devices: 20000, SpreadNetworks: true, Seed: 7})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("open-loop load run on this PC:\n%s", report)
	}
}

// The five states the 20 test cities are spread over.
var (
	perfStateNames = []string{"West Bengal", "Maharashtra", "Karnataka", "Tamil Nadu", "Delhi"}
	perfStates     = []string{"state:west-bengal", "state:maharashtra", "state:karnataka", "state:tamil-nadu", "state:delhi"}
)

func cityID(c int) string { return fmt.Sprintf("01936b2f-0000-7000-8000-0000000c%04d", c) }

func localityID(c, l int) string { return fmt.Sprintf("01936b2f-0000-7000-8000-%04d0000%04d", c, l) }

// seedListings loads n live listings across 20 cities and 1,000 localities.
func seedListings(t *testing.T, e *apptest.Env, n int) {
	t.Helper()
	ctx := context.Background()
	// One transaction without the request statement timeout: bulk loading.
	tx, err := e.App.D.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := func(sql string, args ...any) {
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	q(`SET LOCAL statement_timeout = 0`)
	q(`INSERT INTO identity.users (id, role, email, full_name, status, age_confirmed_at, created_at, updated_at)
		SELECT gen_random_uuid(), (ARRAY['owner','broker'])[1 + i % 2], 'p' || i || '@perf.test', 'Publisher ' || i, 'active', now(), now(), now()
		FROM generate_series(1, 5000) i`)
	for c := range 20 {
		lat, lng := 12+float64(c)*0.9, 72+float64(c)*0.9
		q(`INSERT INTO catalog.cities (id, name, state, centre, popularity) VALUES ($1, $2, $6, ST_SetSRID(ST_MakePoint($3, $4), 4326)::geography, $5)`,
			cityID(c), fmt.Sprintf("City %d", c), lng, lat, 100-c, perfStateNames[c%len(perfStateNames)])
		for l := range 50 {
			pin := fmt.Sprintf("%d%05d", 1+c%9, c*100+l)
			q(`INSERT INTO catalog.localities (id, name, city_id, pincodes, centre, popularity, updated_at)
				VALUES ($1, $2, $3, ARRAY[$4], ST_SetSRID(ST_MakePoint($5, $6), 4326)::geography, $7, now())`,
				localityID(c, l), fmt.Sprintf("%s Sector %d Lake Nagar Colony", []string{"North", "South", "East", "West", "New"}[l%5], l),
				cityID(c), pin, lng+float64(l%10)*0.02, lat+float64(l/10)*0.02, l)
			q(`INSERT INTO catalog.pincodes (pincode, office_name, district, state, location) VALUES ($1, $2, $3, 'State',
				ST_SetSRID(ST_MakePoint($4, $5), 4326)::geography) ON CONFLICT DO NOTHING`,
				pin, fmt.Sprintf("Office %d S.O", l), fmt.Sprintf("City %d", c), lng+float64(l%10)*0.02, lat+float64(l/10)*0.02)
		}
	}
	// Listings: the row the publisher owns, and its search read model row.
	q(`CREATE TEMP TABLE seed AS
		WITH pubs AS (SELECT array_agg(id ORDER BY id) AS p FROM identity.users)
		SELECT gen_random_uuid() AS id, i, c, l,
			(SELECT p FROM pubs)[1 + i % 5000] AS publisher,
			(ARRAY['flat','flat','flat','house','villa','pg','hostel','roommate'])[1 + i % 8] AS category,
			500000 + (i * 7919 % 5500000) AS rent
		FROM (SELECT i, i % 20 AS c, (i / 20) % 50 AS l FROM generate_series(1, $1) i) s`, n)
	q(`INSERT INTO listing.listings (id, publisher_id, publisher_role, category, status, content, name, city, state, pincode,
			city_id, locality_id, location, strength_pct, created_at, updated_at, meaningful_update_at, published_at, last_confirmed_at)
		SELECT s.id, s.publisher, 'owner', s.category, 'live',
			jsonb_build_object('category', s.category, 'name', 'Home ' || s.i, 'address', jsonb_build_object('fullAddress', s.i || ' Road',
				'pincode', l.pincodes[1], 'locality', l.name, 'city', 'City ' || s.c, 'showFullAddress', true),
				'keyword', l.name, 'aliases', jsonb_build_array('Alias ' || s.l), 'photos', '[]'::jsonb,
				'rent', jsonb_build_object('rentPaise', s.rent, 'depositPaise', s.rent * 2), 'terms', jsonb_build_object()),
			'Home ' || s.i, 'City ' || s.c, 'State', l.pincodes[1], l.city_id, l.id,
			ST_Project(l.centre::geometry, (s.i % 3000)::float8, radians(s.i % 360))::geography, 40 + s.i % 60,
			now() - (s.i % 60) * interval '1 day', now(), now() - (s.i % 30) * interval '1 day',
			now() - (s.i % 60) * interval '1 day', now()
		FROM seed s JOIN catalog.localities l ON l.id = ('01936b2f-0000-7000-8000-' || lpad(s.c::text, 4, '0') || '0000' || lpad(s.l::text, 4, '0'))::uuid`)
	q(`INSERT INTO search.listing_search (listing_id, publisher_id, publisher_role, category, city_id, city, locality_id, pincode, location,
			location_exact, keywords, rent_paise, rent_is_from, option_rents, deposit_paise, move_in_paise, area_sqft, bhk, sharing, gender,
			preferences, furnishing, meals, diet, flags, rating_avg, rating_count, photo_count, strength_pct, available_from, published_at,
			updated_at, not_confirmed, card)
		SELECT x.id, x.publisher_id, x.publisher_role, x.category, x.city_id, x.city, x.locality_id, x.pincode, x.location, false,
			lower(x.content->>'keyword' || ' | ' || x.name), (x.content->'rent'->>'rentPaise')::bigint, x.category IN ('pg', 'hostel'),
			CASE WHEN x.category IN ('pg', 'hostel') THEN ARRAY[(x.content->'rent'->>'rentPaise')::bigint] ELSE '{}' END,
			(x.content->'rent'->>'depositPaise')::bigint, (x.content->'rent'->>'rentPaise')::bigint * 3, 300 + (x.strength_pct * 17) % 1700,
			(ARRAY['rk1','bhk1','bhk2','bhk2','bhk3','bhk4'])[1 + x.strength_pct % 6], '{}',
			(ARRAY['male','female','any'])[1 + x.strength_pct % 3],
			ARRAY[(ARRAY['family','bachelorMen','bachelorWomen','students','workingProfessionals'])[1 + x.strength_pct % 5]],
			(ARRAY['furnished','semiFurnished','unfurnished'])[1 + x.strength_pct % 3], '{}', NULL,
			CASE x.strength_pct % 4 WHEN 0 THEN ARRAY['lift','wifi'] WHEN 1 THEN ARRAY['foodIncluded','foodAvailable']
				WHEN 2 THEN ARRAY['petsAllowed','access24h'] ELSE ARRAY['noBrokerage','lift'] END,
			3 + (x.strength_pct % 20) / 10.0, x.strength_pct % 12, 1 + x.strength_pct % 10, x.strength_pct, current_date, x.published_at,
			x.meaningful_update_at, false,
			jsonb_build_object('name', x.name, 'category', x.category, 'publisherRole', 'owner', 'city', x.city,
				'rentPaise', (x.content->'rent'->>'rentPaise')::bigint, 'rentIsFrom', x.category IN ('pg', 'hostel'), 'lockedPhotoCount', 4)
		FROM listing.listings x WHERE x.status = 'live'`)
	// Each listing's state, as the projector stores it (cities spread over
	// five states: a state search reads a fifth of all listings).
	q(`UPDATE listing.listings x SET state = c.state FROM catalog.cities c WHERE c.id = x.city_id`)
	for i, name := range perfStateNames {
		q(`UPDATE search.listing_search s SET state_id = $1 FROM catalog.cities c WHERE c.id = s.city_id AND c.state = $2`, perfStates[i], name)
	}
	// The distance to the city's centre, as the projector stores it.
	q(`UPDATE search.listing_search s SET city_dist_m = ST_Distance(s.location, c.centre, false)
		FROM catalog.cities c WHERE c.id = s.city_id`)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func explain(t *testing.T, e *apptest.Env, dict *catalog.Dictionary, params string) {
	t.Helper()
	v, _ := url.ParseQuery(params)
	q, err := search.ParseQuery(v, dict)
	if err != nil {
		t.Fatal(err)
	}
	sql, args := q.CandidateSQL(e.App.D.S(), e.Clock.Now())
	rows, err := e.App.D.Pool.Query(context.Background(), "EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, SUMMARY ON) "+sql, args...)
	if err != nil {
		t.Fatalf("explain %s: %v", params, err)
	}
	var plan []string
	for rows.Next() {
		var line string
		_ = rows.Scan(&line)
		plan = append(plan, line)
	}
	rows.Close()
	t.Logf("PLAN %s\n%s", params, strings.Join(plan, "\n"))
}

// snapshotCursors makes next-page URLs from fresh first pages.
func snapshotCursors(t *testing.T, e *apptest.Env, n int) []string {
	t.Helper()
	c := e.Client("/v1")
	var out []string
	for i := 0; len(out) < n && i < n*3; i++ {
		path := "/listings/search?placeId=city:" + cityID(i%20) + "&rentMaxPaise=" + strconv.Itoa(1_000_000+i*997%5_000_000)
		res := c.Do(http.MethodGet, path, nil, "")
		if cur, ok := res.Body["nextCursor"].(string); ok {
			out = append(out, path+"&cursor="+url.QueryEscape(cur))
		}
	}
	if len(out) == 0 {
		t.Fatal("no next pages")
	}
	return out
}

// measure sends total requests from 8 concurrent clients and reports the
// server time percentiles.
func measure(t *testing.T, e *apptest.Env, name string, total int, path func() string) {
	t.Helper()
	// Parallel clients: 8 by default; BM_PERF_WORKERS=1 measures each
	// request alone (server time without queueing on this machine).
	workers := 8
	if n, err := strconv.Atoi(os.Getenv("BM_PERF_WORKERS")); err == nil && n > 0 && n <= 64 {
		workers = n
	}
	var mu sync.Mutex
	var times []float64
	statuses := map[int]int{}
	failed := 0 // requests with no response at all (this machine's client side)
	var firstErr error
	jobs := make(chan string)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				req, _ := http.NewRequest(http.MethodGet, e.Server.URL+"/v1"+p, nil)
				// A different address per request: the rate limits are not under test.
				req.Header.Set("CF-Connecting-IP", fmt.Sprintf("10.%d.%d.%d", rand.IntN(255), rand.IntN(255), rand.IntN(255)))
				res, err := e.Server.Client().Do(req)
				if err != nil {
					mu.Lock()
					if failed++; failed == 1 {
						firstErr = err
					}
					mu.Unlock()
					continue
				}
				_ = res.Body.Close()
				ms := 0.0
				if st := res.Header.Get("Server-Timing"); strings.HasPrefix(st, "app;dur=") {
					ms, _ = strconv.ParseFloat(strings.TrimPrefix(st, "app;dur="), 64)
				}
				mu.Lock()
				times = append(times, ms)
				statuses[res.StatusCode]++
				mu.Unlock()
			}
		}()
	}
	wall := time.Now()
	for range total {
		jobs <- path()
	}
	close(jobs)
	wg.Wait()
	elapsed := time.Since(wall)
	slices.Sort(times)
	pct := func(p float64) float64 { return times[min(len(times)-1, int(float64(len(times))*p))] }
	// p99.9 is one request in a thousand: it is printed only when at least
	// ten samples lie above it, which takes 10,000 requests.
	tail := ""
	if len(times) >= 10000 {
		tail = fmt.Sprintf(" p99.9=%.2fms (%d samples above it)", pct(0.999), len(times)-1-int(float64(len(times))*0.999))
	}
	t.Logf("%-55s n=%d p50=%.2fms p95=%.2fms p99=%.2fms%s max=%.2fms rps=%.0f statuses=%v",
		name, len(times), pct(0.50), pct(0.95), pct(0.99), tail, times[len(times)-1], float64(len(times))/elapsed.Seconds(), statuses)
	if failed > 0 {
		t.Logf("%-55s %d of %d requests got no response and are not in the figures; the first error: %v", name, failed, total, firstErr)
	}
}
