package search

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/singleflight"

	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/internal/platform/settings"
)

// Service is the search module: results, counts, helpers, and recent and
// saved searches.
type Service struct {
	d   *core.Deps
	loc *catalog.Locations
	// flight runs one ranking per snapshot key at a time: identical searches
	// arriving together while the snapshot is missing share one query.
	flight singleflight.Group
	// sitemap: the listing sitemap's totals, reused for a minute.
	sitemap sitemapMemo
}

// New builds the search module on the shared location dictionary.
func New(d *core.Deps, loc *catalog.Locations) *Service { return &Service{d: d, loc: loc} }

// Preview is the free preview of BR-10 (bm_api previewFromJson): it is built
// from the stored card only, so no other field can leak.
type Preview struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	Category         string  `json:"category"`
	PublisherRole    string  `json:"publisherRole"`
	City             string  `json:"city"`
	CoverURL         *string `json:"coverUrl"`
	CoverThumbURL    *string `json:"coverThumbUrl"` // the cover at 400 px, for cards
	CoverBlurHash    *string `json:"coverBlurHash"`
	RentPaise        *int64  `json:"rentPaise"`
	RentIsFrom       bool    `json:"rentIsFrom"`
	RatingAvg        float64 `json:"ratingAvg"`
	RatingCount      int     `json:"ratingCount"`
	LockedPhotoCount int     `json:"lockedPhotoCount"`
	Featured         bool    `json:"featured"`
}

// PreviewOf builds a preview from a card and live numbers.
func (s *Service) PreviewOf(id string, c Card, ratingAvg float64, ratingCount int, featured bool) Preview {
	p := Preview{ID: id, Name: c.Name, Category: c.Category, PublisherRole: c.PublisherRole, City: c.City,
		RentPaise: c.RentPaise, RentIsFrom: c.RentIsFrom, RatingAvg: roundToTenth(ratingAvg), RatingCount: ratingCount,
		LockedPhotoCount: c.LockedPhotoCount, Featured: featured}
	if c.CoverKey != "" && s.d.Cfg.CDNBaseURL != "" {
		u := s.d.Cfg.CDNBaseURL + "/" + c.CoverKey
		t := s.d.Cfg.CDNBaseURL + "/" + strings.TrimSuffix(c.CoverKey, ".webp") + "-thumb.webp"
		p.CoverURL, p.CoverThumbURL = &u, &t
	}
	if c.CoverBlurHash != "" {
		b := c.CoverBlurHash
		p.CoverBlurHash = &b
	}
	return p
}

func roundToTenth(v float64) float64 { return float64(int(v*10+0.5)) / 10 }

// Cards loads previews for IDs that are in search, in the given order.
func (s *Service) Cards(ctx context.Context, idList []string) (map[string]Preview, error) {
	out := map[string]Preview{}
	if len(idList) == 0 {
		return out, nil
	}
	rows, err := s.d.Pool.Query(ctx, `SELECT listing_id::text, card, rating_avg::float8, rating_count, featured_until
		FROM search.listing_search WHERE listing_id = ANY ($1::uuid[])`, idList)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := s.d.Now()
	boost := s.d.S().Bool(settings.FeatureBoost)
	for rows.Next() {
		var id string
		var raw []byte
		var avg float64
		var count int
		var featured *time.Time
		if err := rows.Scan(&id, &raw, &avg, &count, &featured); err != nil {
			return nil, err
		}
		var c Card
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		out[id] = s.PreviewOf(id, c, avg, count, boost && featured != nil && featured.After(now))
	}
	return out, rows.Err()
}

// Page is one page of results (bm_api pageFromJson).
type Page struct {
	Items            []Preview        `json:"items"`
	Total            int              `json:"total"` // see snapshot.total
	NextCursor       *string          `json:"nextCursor"`
	TypicalRent      *RentRange       `json:"typicalRent"`
	NearbyLocalities []*catalog.Place `json:"nearbyLocalities"`
}

// RentRange is the typical rent of a place, from low to high.
type RentRange struct {
	LowPaise  int64 `json:"lowPaise"`
	HighPaise int64 `json:"highPaise"`
}

type snapshot struct {
	IDs []string `json:"ids"`
	// More: there were more than MaxCandidates results.
	More bool `json:"more,omitempty"`
}

// total is the result count of SEARCH-07: exact up to MaxCandidates, and
// MaxCandidates+1 meaning "more than 1,000". Duplicate groups count once,
// as they are shown.
func (sn snapshot) total() int {
	if sn.More {
		return MaxCandidates + 1
	}
	return len(sn.IDs)
}

// ranked returns the ranked IDs for q, from the snapshot when fresh (p95 under
// 5 ms) or from the database, then stored for 10 minutes.
func (s *Service) ranked(ctx context.Context, q *Query, key string) (snapshot, error) {
	cache := !strings.HasPrefix(key, noCache)
	if b, ok, err := s.d.KV.Get(ctx, key); cache && err == nil && ok {
		var snap snapshot
		if json.Unmarshal(b, &snap) == nil {
			return snap, nil
		}
	}
	// Requests for the same key share one ranking. It runs without the first
	// caller's cancellation (a closed app must not fail the others waiting),
	// bounded by the database's statement timeout.
	v, err, _ := s.flight.Do(key, func() (any, error) {
		ctx := context.WithoutCancel(ctx)
		cands, err := s.candidates(ctx, q)
		if err != nil {
			return snapshot{}, err
		}
		snap := collapse(cands)
		if b, err := json.Marshal(snap); cache && err == nil {
			_ = s.d.KV.SetCache(ctx, key, b, snapshotTTL)
		}
		return snap, nil
	})
	if err != nil {
		return snapshot{}, err
	}
	return v.(snapshot), nil
}

// collapse keeps the best ranked listing of each confirmed duplicate group
// (BR-34), up to MaxCandidates.
func collapse(cands []candidate) snapshot {
	var snap snapshot
	snap.IDs = make([]string, 0, min(len(cands), MaxCandidates))
	groups := map[string]bool{}
	for _, c := range cands {
		if c.group != nil {
			if groups[*c.group] {
				continue
			}
			groups[*c.group] = true
		}
		if len(snap.IDs) == MaxCandidates {
			snap.More = true
			break
		}
		snap.IDs = append(snap.IDs, c.id)
	}
	return snap
}

// candidate is one ranked row: a listing and its duplicate group.
type candidate struct {
	id    string
	group *string
}

// candidates are the ranked rows of the candidate query (section 21.4 C).
func (s *Service) candidates(ctx context.Context, q *Query) ([]candidate, error) {
	sql, args := q.build(s.d.S(), s.d.Now(), MaxCandidates+50)
	rows, err := s.d.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.group); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Search runs the pipeline of section 21.4 C.
func (s *Service) Search(ctx context.Context, q *Query, cursor string) (*Page, error) {
	key, err := s.snapshotKey(ctx, q)
	if err != nil {
		return nil, err
	}
	offset := 0
	if cursor != "" {
		c, err := DecodeCursor(cursor)
		if err != nil {
			return nil, err
		}
		// A snapshot from an older version is never used again: the same
		// query is ranked afresh under the current key and the page continues
		// at the offset.
		offset = c.Offset
	}
	snap, err := s.ranked(ctx, q, key)
	if err != nil {
		return nil, err
	}
	ids := snap.IDs
	end := min(offset+PageSize, len(ids))
	pageIDs := []string{}
	if offset < len(ids) {
		pageIDs = ids[offset:end]
	}
	cards, err := s.Cards(ctx, pageIDs)
	if err != nil {
		return nil, err
	}
	page := &Page{Items: []Preview{}, Total: snap.total(), NearbyLocalities: []*catalog.Place{}}
	for _, id := range pageIDs {
		if c, ok := cards[id]; ok {
			c.Featured = false
			page.Items = append(page.Items, c)
		}
	}
	page.Items = s.featuredSlots(ctx, q, ids, page.Items, offset)
	if end < len(ids) {
		next := Cursor{Key: key, Offset: end}.Encode()
		page.NextCursor = &next
	}
	if offset == 0 {
		if s.d.S().Bool(settings.FeaturePriceInsight) {
			page.TypicalRent, err = s.typicalRent(ctx, q)
			if err != nil {
				return nil, err
			}
		}
		if page.Total < 5 {
			page.NearbyLocalities = s.nearby(q)
		}
		s.recordStats(ctx, q, page.Total)
	}
	return page, nil
}

// featuredSlots puts boosted listings that match this search into the
// labelled positions (section 4.7): at most 2 per page, never one listing in
// both slots, never two from one publisher on a page, rotating fairly.
func (s *Service) featuredSlots(ctx context.Context, q *Query, ranked []string, items []Preview, offset int) []Preview {
	st := s.d.S()
	if !st.Bool(settings.FeatureBoost) || (q.Place == nil && !q.NearMe) || len(ranked) == 0 {
		return items
	}
	rows, err := s.d.Pool.Query(ctx, `SELECT listing_id::text, publisher_id::text FROM search.listing_search
		WHERE listing_id = ANY ($1::uuid[]) AND featured_until > $2`, ranked, s.d.Now())
	if err != nil {
		return items
	}
	type f struct{ id, publisher string }
	var pool []f
	for rows.Next() {
		var x f
		if err := rows.Scan(&x.id, &x.publisher); err != nil {
			rows.Close()
			return items
		}
		pool = append(pool, x)
	}
	rows.Close()
	// Featured slots are an extra: a failed read shows the page without them.
	if rows.Err() != nil || len(pool) == 0 {
		return items
	}
	// Fair rotation of Featured slots, not a secret: a seeded PRNG is right.
	r := rand.New(rand.NewPCG(uint64(max(offset, 0))+1, uint64(max(s.d.Now().Unix()/60, 0)))) // #nosec G404 G115 -- non-negative, not security-relevant
	r.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	var picked []string
	publishers := map[string]bool{}
	for _, x := range pool {
		if len(picked) == 2 {
			break
		}
		if publishers[x.publisher] {
			continue
		}
		publishers[x.publisher] = true
		picked = append(picked, x.id)
	}
	cards, err := s.Cards(ctx, picked)
	if err != nil {
		return items
	}
	slots := []int{st.Int(settings.BoostSlotFirst) - 1, st.Int(settings.BoostSlotSecond) - 1}
	out := slices.Clone(items)
	for i, id := range picked {
		c, ok := cards[id]
		if !ok {
			continue
		}
		c.Featured = true
		pos := min(slots[i], len(out))
		out = slices.Insert(out, pos, c)
	}
	return out
}

// typicalRent is the middle 50% of live rents for the locality and category,
// shown with 5 or more live listings, cached for an hour.
func (s *Service) typicalRent(ctx context.Context, q *Query) (*RentRange, error) {
	if q.Place == nil || q.Place.LocalityID == "" {
		return nil, nil
	}
	category := ""
	if q.Filters.Category != nil {
		category = *q.Filters.Category
	}
	key := "insight:" + q.Place.LocalityID + ":" + category
	if b, ok, err := s.d.KV.Get(ctx, key); err == nil && ok {
		if string(b) == "null" {
			return nil, nil
		}
		var r RentRange
		if json.Unmarshal(b, &r) == nil {
			return &r, nil
		}
	}
	var lo, hi *float64
	var n int
	err := s.d.Pool.QueryRow(ctx, `SELECT percentile_cont(0.25) WITHIN GROUP (ORDER BY rent_paise),
			percentile_cont(0.75) WITHIN GROUP (ORDER BY rent_paise), count(*)
		FROM search.listing_search WHERE locality_id = $1 AND ($2 = '' OR category = $2) AND rent_paise IS NOT NULL`,
		q.Place.LocalityID, category).Scan(&lo, &hi, &n)
	if err != nil {
		return nil, err
	}
	var out *RentRange
	if n >= 5 && lo != nil && hi != nil {
		out = &RentRange{LowPaise: roundRupees(*lo), HighPaise: roundRupees(*hi)}
	}
	b, _ := json.Marshal(out)
	_ = s.d.KV.SetCache(ctx, key, b, time.Hour)
	return out, nil
}

// roundRupees rounds to the nearest 100 rupees for display.
func roundRupees(paise float64) int64 { return int64(paise/10000+0.5) * 10000 }

// nearby suggests other localities close to the search when results are few.
func (s *Service) nearby(q *Query) []*catalog.Place {
	lat, lng, ok := q.centre()
	if !ok {
		return []*catalog.Place{}
	}
	return s.loc.Dict().Near(lat, lng, 10, 5, q.PlaceID)
}

// recordStats counts searches and zero results per place without personal
// data (section 21.4 K), off the request path.
func (s *Service) recordStats(ctx context.Context, q *Query, total int) {
	if q.PlaceID == "" {
		return
	}
	city := ""
	if q.Place != nil {
		city = q.Place.CityID
	}
	// Buffered and written in batches: popular places get no hot-row lock.
	s.d.Recorder.Search(ist.Date(s.d.Now()), q.PlaceID, city, total == 0, q.Filters.active())
}

// Count is the live count for the filter sheet: the same total the search
// itself shows (duplicate groups once; more than 1,000 as 1,001). It ranks
// through the same snapshot cache, so the search that follows "Show homes"
// reads the snapshot the count built.
func (s *Service) Count(ctx context.Context, q *Query) (int, error) {
	key, err := s.snapshotKey(ctx, q)
	if err != nil {
		return 0, err
	}
	snap, err := s.ranked(ctx, q, key)
	if err != nil {
		return 0, err
	}
	return snap.total(), nil
}

// snapshotKey is the cache key of a query's ranked snapshot under the current
// versions of its city and of all cities.
func (s *Service) snapshotKey(ctx context.Context, q *Query) (string, error) {
	// The city's and all of India's versions, in one round trip.
	v, err := s.d.KV.Versions(ctx, versionKey(q.cityKey()), versionKey(""))
	if err == nil {
		return q.key(v[0]*1_000_003 + v[1]), nil
	}
	if kv.IsDown(err) {
		return noCache + q.key(-1), nil
	}
	return "", err
}

// noCache prefixes the key of a search ranked during a Redis outage: it is
// neither read from nor written to the snapshot cache.
const noCache = "nocache:"

// Helpers and parse

// Chip is a quick filter shown under the search box.
type Chip struct {
	ID      string          `json:"id"`
	Label   string          `json:"label"`
	Filters json.RawMessage `json:"filters"`
}

// Helpers are the quick chips, popular localities and Featured carousel.
func (s *Service) Helpers(ctx context.Context, cityID string) (map[string]any, error) {
	chips := []Chip{}
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text, label, filters FROM search.quick_chips WHERE active ORDER BY position, label`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c Chip
		if err := rows.Scan(&c.ID, &c.Label, &c.Filters); err != nil {
			rows.Close()
			return nil, err
		}
		chips = append(chips, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	popular := []*catalog.Place{}
	if ids.Valid(cityID) {
		rows, err := s.d.Pool.Query(ctx, `SELECT place_id FROM search.place_stats WHERE city_id = $1 AND day >= $2 AND place_id LIKE 'loc:%'
			GROUP BY place_id ORDER BY sum(searches) DESC LIMIT 8`, cityID, ist.Date(s.d.Now()).AddDate(0, 0, -30))
		if err != nil {
			return nil, err
		}
		dict := s.loc.Dict()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if p, ok := dict.Lookup(id); ok {
				popular = append(popular, p)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(popular) == 0 {
			popular = dict.Popular(cityID, 8)
		}
	}
	featured := []Preview{}
	st := s.d.S()
	if st.Bool(settings.FeatureBoost) && ids.Valid(cityID) && st.Int(settings.BoostCarousel) > 0 {
		rows, err := s.d.Pool.Query(ctx, `SELECT listing_id::text FROM search.listing_search WHERE city_id = $1 AND featured_until > $2
			ORDER BY random() LIMIT $3`, cityID, s.d.Now(), st.Int(settings.BoostCarousel))
		if err != nil {
			return nil, err
		}
		var list []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			list = append(list, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		cards, err := s.Cards(ctx, list)
		if err != nil {
			return nil, err
		}
		for _, id := range list {
			if c, ok := cards[id]; ok {
				featured = append(featured, c)
			}
		}
	}
	return map[string]any{"quickChips": chips, "popularLocalities": popular, "featured": featured}, nil
}

// Recent and saved searches

// recentSlots bounds the background writes of remember. Each one waits up to
// two seconds for a database connection; without a bound a busy database
// would leave one waiting goroutine per signed-in search, growing with the
// very load that made it busy.
var recentSlots = make(chan struct{}, 32)

func (s *Service) remember(ctx context.Context, userID string, q *Query) {
	if q.Place == nil {
		return
	}
	b, err := json.Marshal(q.Place)
	if err != nil {
		return
	}
	select {
	case recentSlots <- struct{}{}:
	default:
		return // busy: the recent list misses one search rather than joining a queue
	}
	go func() {
		defer func() { <-recentSlots }()
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, err := s.d.Pool.Exec(c, `WITH up AS (
				INSERT INTO search.recent_searches (user_id, place_id, place, at) VALUES ($1, $2, $3, $4)
				ON CONFLICT (user_id, place_id) DO UPDATE SET at = excluded.at, place = excluded.place)
			DELETE FROM search.recent_searches WHERE user_id = $1 AND place_id NOT IN (
				SELECT place_id FROM search.recent_searches WHERE user_id = $1 ORDER BY at DESC LIMIT 9) AND place_id <> $2`,
			userID, q.PlaceID, b, s.d.Now())
		if err != nil {
			slog.Warn("recent search not saved", "err", err)
		}
	}()
}

// Recent returns the last 10 places the user searched, newest first.
func (s *Service) Recent(ctx context.Context, userID string) ([]json.RawMessage, error) {
	rows, err := s.d.Pool.Query(ctx, `SELECT place FROM search.recent_searches WHERE user_id = $1 ORDER BY at DESC LIMIT 10`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []json.RawMessage{}
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Saved is a saved search (bm_api savedSearchFromJson).
type Saved struct {
	ID        string          `json:"id"`
	Query     json.RawMessage `json:"query"`
	CreatedAt time.Time       `json:"createdAt"`
}

// SavedQuery is the stored form of a saved search (bm_api queryToJson).
type SavedQuery struct {
	Place    *catalog.Place `json:"place"`
	NearMe   bool           `json:"nearMe"`
	RadiusKm int            `json:"radiusKm"`
	Sort     string         `json:"sort"`
	Filters  Filters        `json:"filters"`
}

// SavedList returns the user's saved searches, newest first.
func (s *Service) SavedList(ctx context.Context, userID string) ([]Saved, error) {
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text, query, created_at FROM search.saved_searches WHERE user_id = $1 ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Saved{}
	for rows.Next() {
		var sv Saved
		if err := rows.Scan(&sv.ID, &sv.Query, &sv.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, sv)
	}
	return out, rows.Err()
}

// Save stores a saved search (up to 10 per tenant). The place is re-read
// from the dictionary so stored places are always real.
func (s *Service) Save(ctx context.Context, userID string, raw SavedQuery) (*Saved, error) {
	if err := s.d.Feature(settings.FeatureSavedSearchAlerts); err != nil {
		return nil, err
	}
	if raw.Place == nil {
		return nil, apperr.Field("query", "Choose a place to save a search.")
	}
	p, ok := s.loc.Dict().Lookup(raw.Place.ID)
	if !ok {
		return nil, apperr.Field("place", "Unknown place.")
	}
	raw.Place = p
	raw.NearMe = false // a position is never stored
	if !slices.Contains(Radii, raw.RadiusKm) {
		raw.RadiusKm = DefaultRadiusKm
	}
	if !domain.In(raw.Sort, domain.Sorts) {
		raw.Sort = "bestMatch"
	}
	// Normalise filters through the same validation as a search.
	vals := filterValues(raw.Filters)
	vals["placeId"] = []string{p.ID}
	q, err := ParseQuery(vals, s.loc.Dict())
	if err != nil {
		return nil, err
	}
	raw.Filters = q.Filters
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	sv := &Saved{ID: ids.New(), Query: b, CreatedAt: s.d.Now()}
	limit := s.d.S().Int(settings.MaxSavedSearches)
	err = func() error {
		tx, err := s.d.Pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(context.WithoutCancel(ctx))
		// One save at a time per user, so the limit holds under concurrency.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "saved:"+userID); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM search.saved_searches WHERE user_id = $1`, userID).Scan(&n); err != nil {
			return err
		}
		if n >= limit {
			return apperr.Msg(apperr.Validation, "You can keep up to "+strconv.Itoa(limit)+" saved searches.")
		}
		// Where it searches is stored too, so alerts look only nearby.
		var cityID *string
		var lat, lng *float64
		radius := raw.RadiusKm
		switch {
		case p.Kind == "city":
			cityID = &p.CityID
		case p.Kind == "district" && (p.Lat != 0 || p.Lng != 0):
			// The district's PIN codes all lie within its covering radius.
			lat, lng, radius = &p.Lat, &p.Lng, p.RadiusKm
		case p.Lat != 0 || p.Lng != 0:
			lat, lng = &p.Lat, &p.Lng
		}
		if _, err := tx.Exec(ctx, `INSERT INTO search.saved_searches (id, user_id, query, city_id, centre, radius_km, created_at)
			VALUES ($1, $2, $3, nullif($4, '')::uuid,
				CASE WHEN $5::float8 IS NULL THEN NULL ELSE ST_SetSRID(ST_MakePoint($6, $5), 4326)::geography END, $7, $8)`,
			sv.ID, userID, b, cityID, lat, lng, radius, sv.CreatedAt); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}()
	return sv, err
}

// DeleteSaved removes one of the user's saved searches.
func (s *Service) DeleteSaved(ctx context.Context, userID, id string) error {
	if !ids.Valid(id) {
		return apperr.New(apperr.NotFound)
	}
	tag, err := s.d.Pool.Exec(ctx, `DELETE FROM search.saved_searches WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.New(apperr.NotFound)
	}
	return nil
}

// filterValues turns filters back into query parameters.
func filterValues(f Filters) map[string][]string {
	v := map[string][]string{}
	put := func(k string, s *string) {
		if s != nil {
			v[k] = []string{*s}
		}
	}
	putN := func(k string, n *int64) {
		if n != nil {
			v[k] = []string{strconv.FormatInt(*n, 10)}
		}
	}
	putA := func(k string, n *int) {
		if n != nil {
			v[k] = []string{strconv.Itoa(*n)}
		}
	}
	putL := func(k string, l []string) {
		if len(l) > 0 {
			v[k] = []string{strings.Join(l, ",")}
		}
	}
	put("category", f.Category)
	putN("rentMinPaise", f.RentMinPaise)
	putN("rentMaxPaise", f.RentMaxPaise)
	putL("bhk", f.BHK)
	putL("sharing", f.Sharing)
	putL("furnishing", f.Furnishing)
	putL("preferences", f.Preferences)
	put("gender", f.Gender)
	putL("publishers", f.Publishers)
	putL("meals", f.Meals)
	put("diet", f.Diet)
	putL("flags", f.Flags)
	put("availableBy", f.AvailableBy)
	putN("maxMoveInPaise", f.MaxMoveInPaise)
	putN("maxDepositPaise", f.MaxDepositPaise)
	putA("areaMinSqft", f.AreaMinSqft)
	putA("areaMaxSqft", f.AreaMaxSqft)
	return v
}

// HTTP

// Mount registers the search routes.
func (s *Service) Mount(r chi.Router) {
	r.Get("/listings/search", httpx.H(s.handleSearch))
	r.Get("/listings/search/count", httpx.H(s.handleCount))
	r.Post("/challenge", httpx.H(s.handleChallenge))
	r.Get("/search/helpers", httpx.H(s.handleHelpers))
	r.Get("/search/parse", httpx.H(s.handleParse))
	r.Get("/search/suggest", httpx.H(s.handleSuggest))
	r.Get("/me/recent-searches", httpx.H(s.handleRecent))
	r.Delete("/me/recent-searches", httpx.H(s.handleClearRecent))
	r.Get("/me/saved-searches", httpx.H(s.handleSaved))
	r.Post("/me/saved-searches", httpx.H(s.handleSave))
	r.Delete("/me/saved-searches", httpx.H(s.handleDeleteSaved))
	r.Get("/public/sitemap", httpx.H(s.handleSitemapIndex))
	r.Get("/public/sitemap/{page}", httpx.H(s.handleSitemapPage))
}

// searchers: guests and tenants search; owners and brokers have no search
// (BR-05).
func searcher(r *http.Request) (auth.Principal, bool, error) {
	p, ok := auth.From(r.Context())
	if ok && p.Role != "tenant" {
		return p, ok, apperr.Msg(apperr.Forbidden, "Search is for tenants.")
	}
	return p, ok, nil
}

func (s *Service) handleSearch(w http.ResponseWriter, r *http.Request) error {
	p, signedIn, err := searcher(r)
	if err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "search", s.d.S().Int(settings.RateSearch)); err != nil {
		return err
	}
	// Result pages are what a scraper pages through (ACCESS-04).
	if err := s.d.Guard(r.Context(), "search"); err != nil {
		return err
	}
	q, err := ParseQuery(r.URL.Query(), s.loc.Dict())
	if err != nil {
		return err
	}
	cursor := r.URL.Query().Get("cursor")
	page, err := s.Search(r.Context(), q, cursor)
	if err != nil {
		return err
	}
	if signedIn && cursor == "" {
		s.remember(r.Context(), p.UserID, q)
	}
	// Results are free previews, the same for everyone: micro-cached at the
	// edge for 1 second (section 22.1), except near-me (a position).
	if !q.NearMe && !signedIn {
		httpx.Public(w, time.Second)
	}
	return httpx.OK(w, page)
}

// ZeroResultPlace is a place where searches found nothing (SEARCH-17), for
// staff to add localities and aliases. No personal data.
type ZeroResultPlace struct {
	PlaceID     string `json:"placeId"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	City        string `json:"city"`
	State       string `json:"state"`
	Searches    int    `json:"searches"`
	ZeroResults int    `json:"zeroResults"`
	// WithFilters of the zero results had filters applied: the place has
	// homes, just not with those filters.
	WithFilters int `json:"withFilters"`
}

// ZeroResults lists the places with the most zero-result searches over the
// last days.
func (s *Service) ZeroResults(ctx context.Context, days int) ([]ZeroResultPlace, error) {
	if days < 1 || days > 90 {
		return nil, apperr.Field("days", "Choose 1 to 90 days.")
	}
	rows, err := s.d.Pool.Query(ctx, `SELECT place_id, sum(searches)::int, sum(zero_results)::int, sum(zero_filtered)::int
		FROM search.place_stats WHERE day > $1 GROUP BY place_id HAVING sum(zero_results) > 0
		ORDER BY sum(zero_results) DESC, place_id LIMIT 100`, ist.Date(s.d.Now()).AddDate(0, 0, -days))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dict := s.loc.Dict()
	out := []ZeroResultPlace{}
	for rows.Next() {
		var z ZeroResultPlace
		if err := rows.Scan(&z.PlaceID, &z.Searches, &z.ZeroResults, &z.WithFilters); err != nil {
			return nil, err
		}
		z.Name, z.Kind = z.PlaceID, "unknown"
		if p, ok := dict.Lookup(z.PlaceID); ok {
			z.Name, z.Kind, z.City, z.State = p.Name, p.Kind, p.City, p.State
		}
		out = append(out, z)
	}
	return out, rows.Err()
}

// handleChallenge lifts a network's scraping block after a passed Turnstile
// challenge: many people can share one address (ACCESS-04).
func (s *Service) handleChallenge(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Token string `json:"token"`
	}
	if err := httpx.Decode(r, &in, 4<<10); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "challenge", 10); err != nil {
		return err
	}
	if s.d.Turnstile == nil {
		return apperr.New(apperr.Unavailable)
	}
	client := httpx.ClientOf(r.Context())
	if err := s.d.Turnstile.Verify(r.Context(), in.Token, client.IP); err != nil {
		return apperr.Msg(apperr.Forbidden, "The check did not pass. Please try again.")
	}
	// The guard counts a network (a /64 for IPv6), so that is what is cleared.
	if err := s.d.ClearNetwork(r.Context(), client.Network()); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleCount(w http.ResponseWriter, r *http.Request) error {
	if _, _, err := searcher(r); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "search", s.d.S().Int(settings.RateSearch)); err != nil {
		return err
	}
	q, err := ParseQuery(r.URL.Query(), s.loc.Dict())
	if err != nil {
		return err
	}
	n, err := s.Count(r.Context(), q)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]int{"total": n})
}

func (s *Service) handleHelpers(w http.ResponseWriter, r *http.Request) error {
	h, err := s.Helpers(r.Context(), r.URL.Query().Get("city"))
	if err != nil {
		return err
	}
	httpx.Public(w, time.Minute)
	httpx.WriteJSON(w, http.StatusOK, h)
	return nil
}

func (s *Service) handleParse(w http.ResponseWriter, r *http.Request) error {
	if err := s.d.Feature(settings.FeatureVoiceSearch); err != nil {
		return err
	}
	text := r.URL.Query().Get("q")
	if len(text) > 300 {
		return apperr.Field("q", "Too long.")
	}
	if err := s.d.Limit(r.Context(), "suggest", s.d.S().Int(settings.RateSuggest)); err != nil {
		return err
	}
	return httpx.OK(w, s.Parse(text))
}

func (s *Service) handleRecent(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	items, err := s.Recent(r.Context(), p.UserID)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleClearRecent(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	if _, err := s.d.Pool.Exec(r.Context(), `DELETE FROM search.recent_searches WHERE user_id = $1`, p.UserID); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleSaved(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.RequireRole(r.Context(), "tenant")
	if err != nil {
		return err
	}
	items, err := s.SavedList(r.Context(), p.UserID)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleSave(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.RequireRole(r.Context(), "tenant")
	if err != nil {
		return err
	}
	var in struct {
		Query SavedQuery `json:"query"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	sv, err := s.Save(r.Context(), p.UserID, in.Query)
	if err != nil {
		return err
	}
	return httpx.OK(w, sv)
}

func (s *Service) handleDeleteSaved(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.RequireRole(r.Context(), "tenant")
	if err != nil {
		return err
	}
	var in struct {
		ID string `json:"id"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.DeleteSaved(r.Context(), p.UserID, in.ID); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// Alerts

// MatchSaved finds saved searches matched by a listing that just went live
// (ALERT-01). Each saved query is run against just this listing.
func (s *Service) MatchSaved(ctx context.Context, listingID string) ([]string, error) {
	if !ids.Valid(listingID) {
		return nil, nil
	}
	// Only saved searches around the listing are candidates: its city, or a
	// centre within the search's radius (the GiST index finds them); a
	// district covers more than 25 km; a place with no position at all is
	// always checked. Each candidate is then matched exactly below.
	//
	// Four separate lookups, not one join with OR between them: as one
	// condition no index could be used, and every saved search in the
	// country had its distance to the listing computed (192 ms against 50 ms
	// at 2 lakh saved searches).
	rows, err := s.d.Pool.Query(ctx, `WITH l AS (SELECT city_id, location FROM search.listing_search WHERE listing_id = $1)
		SELECT s.id::text, s.user_id::text, s.query FROM (
			SELECT s.id FROM l JOIN search.saved_searches s ON s.centre IS NULL AND s.city_id = l.city_id
			UNION
			SELECT s.id FROM l JOIN search.saved_searches s ON s.centre IS NULL AND s.city_id IS NULL
			UNION
			SELECT s.id FROM l JOIN search.saved_searches s ON ST_DWithin(s.centre, l.location, 26000)
				AND ST_DWithin(s.centre, l.location, s.radius_km * 1000 + 1000)
			UNION
			SELECT s.id FROM l JOIN search.saved_searches s ON s.radius_km > 25
				AND ST_DWithin(s.centre, l.location, s.radius_km * 1000 + 1000)) hit
		JOIN search.saved_searches s ON s.id = hit.id
		JOIN identity.users u ON u.id = s.user_id AND u.status = 'active'`, listingID)
	if err != nil {
		return nil, err
	}
	type saved struct {
		id, user string
		q        SavedQuery
	}
	var list []saved
	dict := s.loc.Dict()
	for rows.Next() {
		var sv saved
		var raw []byte
		if err := rows.Scan(&sv.id, &sv.user, &raw); err != nil {
			rows.Close()
			return nil, err
		}
		if json.Unmarshal(raw, &sv.q) != nil || sv.q.Place == nil {
			continue
		}
		list = append(list, sv)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Each saved query is the same condition its search would use; up to
	// matchBatch of them are checked against the listing in one statement
	// (one round trip instead of one per saved search).
	var matched []string
	for start := 0; start < len(list); start += matchBatch {
		part := list[start:min(start+matchBatch, len(list))]
		b := &sqlBuilder{}
		target := b.arg(listingID)
		cases := make([]string, 0, len(part))
		for i, sv := range part {
			vals := filterValues(sv.q.Filters)
			vals["placeId"] = []string{sv.q.Place.ID}
			vals["radiusKm"] = []string{strconv.Itoa(sv.q.RadiusKm)}
			q, err := ParseQuery(vals, dict)
			if err != nil {
				continue // a place or filter that no longer exists
			}
			cases = append(cases, "CASE WHEN "+q.predicate(b)+" THEN "+strconv.Itoa(i)+" END")
		}
		if len(cases) == 0 {
			continue
		}
		var hits []int32
		err := s.d.Pool.QueryRow(ctx, `SELECT array_remove(ARRAY[`+strings.Join(cases, ", ")+`]::int[], NULL)
			FROM search.listing_search WHERE listing_id = `+target, b.args...).Scan(&hits)
		if errors.Is(err, pgx.ErrNoRows) {
			return matched, nil // the listing left search meanwhile
		}
		if err != nil {
			return nil, err
		}
		for _, h := range hits {
			if int(h) < len(part) {
				matched = append(matched, part[h].id+"|"+part[h].user)
			}
		}
	}
	return matched, nil
}

// matchBatch is how many saved searches one statement checks: about 15
// parameters each keeps a statement far below PostgreSQL's 65,535.
const matchBatch = 500
