package loadtest

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// The five states the 20 seeded cities are spread over.
var (
	StateNames = []string{"West Bengal", "Maharashtra", "Karnataka", "Tamil Nadu", "Delhi"}
	States     = []string{"state:west-bengal", "state:maharashtra", "state:karnataka", "state:tamil-nadu", "state:delhi"}
)

// CityID is the ID of seeded city c (0 to 19).
func CityID(c int) string { return fmt.Sprintf("01936b2f-0000-7000-8000-0000000c%04d", c) }

// LocalityID is the ID of locality l (0 to 49) of seeded city c.
func LocalityID(c, l int) string { return fmt.Sprintf("01936b2f-0000-7000-8000-%04d0000%04d", c, l) }

// ErrNotEmpty is returned by Seed for a database that already holds accounts
// or listings.
var ErrNotEmpty = errors.New("loadtest: the database already holds accounts or listings; test data is loaded into an empty database only")

// Seed loads n live listings across 20 cities and 1,000 localities, with
// 5,000 publishers, into an empty database: the data the load run and the
// speed test read. It refuses a database that holds any account or listing,
// so it cannot add test rows to real data.
func Seed(ctx context.Context, pool *pgxpool.Pool, n int) error {
	if n <= 0 {
		return errors.New("loadtest: the number of listings must be positive")
	}
	// One transaction without the request statement timeout: bulk loading.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var held int
	if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM identity.users) + (SELECT count(*) FROM listing.listings)`).Scan(&held); err != nil {
		return err
	}
	if held > 0 {
		return ErrNotEmpty
	}
	var failed error
	q := func(sql string, args ...any) {
		if failed != nil {
			return
		}
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			failed = fmt.Errorf("loadtest: seed: %w", err)
		}
	}
	q(`SET LOCAL statement_timeout = 0`)
	q(`INSERT INTO identity.users (id, role, email, full_name, status, age_confirmed_at, created_at, updated_at)
		SELECT gen_random_uuid(), (ARRAY['owner','broker'])[1 + i % 2], 'p' || i || '@perf.test', 'Publisher ' || i, 'active', now(), now(), now()
		FROM generate_series(1, 5000) i`)
	for c := range 20 {
		lat, lng := 12+float64(c)*0.9, 72+float64(c)*0.9
		q(`INSERT INTO catalog.cities (id, name, state, centre, popularity) VALUES ($1, $2, $6, ST_SetSRID(ST_MakePoint($3, $4), 4326)::geography, $5)`,
			CityID(c), fmt.Sprintf("City %d", c), lng, lat, 100-c, StateNames[c%len(StateNames)])
		for l := range 50 {
			pin := fmt.Sprintf("%d%05d", 1+c%9, c*100+l)
			q(`INSERT INTO catalog.localities (id, name, city_id, pincodes, centre, popularity, updated_at)
				VALUES ($1, $2, $3, ARRAY[$4], ST_SetSRID(ST_MakePoint($5, $6), 4326)::geography, $7, now())`,
				LocalityID(c, l), fmt.Sprintf("%s Sector %d Lake Nagar Colony", []string{"North", "South", "East", "West", "New"}[l%5], l),
				CityID(c), pin, lng+float64(l%10)*0.02, lat+float64(l/10)*0.02, l)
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
	for i, name := range StateNames {
		q(`UPDATE search.listing_search s SET state_id = $1 FROM catalog.cities c WHERE c.id = s.city_id AND c.state = $2`, States[i], name)
	}
	// The distance to the city's centre, as the projector stores it.
	q(`UPDATE search.listing_search s SET city_dist_m = ST_Distance(s.location, c.centre, false)
		FROM catalog.cities c WHERE c.id = s.city_id`)
	if failed != nil {
		return failed
	}
	return tx.Commit(ctx)
}
