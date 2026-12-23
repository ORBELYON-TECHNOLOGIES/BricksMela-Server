package search

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/settings"
)

// Radii offered (section 21.4 C) and the page size.
var Radii = []int{2, 5, 10, 25}

const (
	DefaultRadiusKm = 5
	PageSize        = 20
	MaxCandidates   = 1000
	snapshotTTL     = 10 * time.Minute
)

// Filters are section 21.4 F (bm_api SearchFilters).
type Filters struct {
	Category        *string  `json:"category,omitempty"`
	RentMinPaise    *int64   `json:"rentMinPaise,omitempty"`
	RentMaxPaise    *int64   `json:"rentMaxPaise,omitempty"`
	BHK             []string `json:"bhk,omitempty"`
	Sharing         []string `json:"sharing,omitempty"`
	Furnishing      []string `json:"furnishing,omitempty"`
	Preferences     []string `json:"preferences,omitempty"`
	Gender          *string  `json:"gender,omitempty"`
	Publishers      []string `json:"publishers,omitempty"`
	Meals           []string `json:"meals,omitempty"`
	Diet            *string  `json:"diet,omitempty"`
	Flags           []string `json:"flags,omitempty"`
	MaxMoveInPaise  *int64   `json:"maxMoveInPaise,omitempty"`
	MaxDepositPaise *int64   `json:"maxDepositPaise,omitempty"`
	AreaMinSqft     *int     `json:"areaMinSqft,omitempty"`
	AreaMaxSqft     *int     `json:"areaMaxSqft,omitempty"`
	// AvailableBy keeps homes available on or before this date (YYYY-MM-DD).
	AvailableBy *string `json:"availableBy,omitempty"`
}

// active reports whether any filter is set.
func (f Filters) active() bool {
	return f.Category != nil || f.RentMinPaise != nil || f.RentMaxPaise != nil || len(f.BHK) > 0 || len(f.Sharing) > 0 ||
		len(f.Furnishing) > 0 || len(f.Preferences) > 0 || f.Gender != nil || len(f.Publishers) > 0 || len(f.Meals) > 0 ||
		f.Diet != nil || len(f.Flags) > 0 || f.MaxMoveInPaise != nil || f.MaxDepositPaise != nil || f.AreaMinSqft != nil ||
		f.AreaMaxSqft != nil || f.AvailableBy != nil
}

// Query is one normalised search.
type Query struct {
	PlaceID  string
	Place    *catalog.Place
	NearMe   bool
	Lat, Lng float64
	RadiusKm int
	Sort     string
	Filters  Filters
}

// ParseQuery reads and validates query parameters. Unknown values are
// rejected, never guessed (section 21.4 C, step 1).
func ParseQuery(v url.Values, dict *catalog.Dictionary) (*Query, error) {
	q := &Query{RadiusKm: DefaultRadiusKm, Sort: "bestMatch"}
	r := &params{v: v, bad: map[string]string{}}
	r.where(q, dict)
	r.filters(&q.Filters)
	f := &q.Filters
	if f.RentMinPaise != nil && f.RentMaxPaise != nil && *f.RentMinPaise > *f.RentMaxPaise {
		r.bad["rentMinPaise"] = "Minimum is above maximum."
	}
	if f.AreaMinSqft != nil && f.AreaMaxSqft != nil && *f.AreaMinSqft > *f.AreaMaxSqft {
		r.bad["areaMinSqft"] = "Minimum is above maximum."
	}
	// Every search is scoped: a state, city, area or PIN code, or Near me
	// (never all of India at once).
	if q.Place == nil && !q.NearMe && r.bad["placeId"] == "" && r.bad["lat"] == "" {
		r.bad["placeId"] = "Choose a state, city, area or PIN code."
	}
	if _, _, ok := q.centre(); (q.Sort == "nearest" || q.Sort == "farthest") && !ok {
		r.bad["sort"] = "Choose a city, area or Near me to sort by distance."
	}
	if len(r.bad) > 0 {
		return nil, apperr.Fields(r.bad)
	}
	return q, nil
}

// params reads query parameters, collecting a message for each bad one.
type params struct {
	v   url.Values
	bad map[string]string
}

// where reads the place, Near me, radius and sort.
func (r *params) where(q *Query, dict *catalog.Dictionary) {
	if id := r.v.Get("placeId"); id != "" {
		if p, ok := dict.Lookup(id); ok {
			q.PlaceID, q.Place = id, p
		} else {
			r.bad["placeId"] = "Unknown place."
		}
	}
	if r.v.Get("lat") != "" || r.v.Get("lng") != "" {
		lat, latErr := strconv.ParseFloat(r.v.Get("lat"), 64)
		lng, lngErr := strconv.ParseFloat(r.v.Get("lng"), 64)
		if latErr != nil || lngErr != nil || lat < 6 || lat > 37.5 || lng < 68 || lng > 97.5 {
			r.bad["lat"] = "Location outside India."
		} else {
			q.NearMe, q.Lat, q.Lng = true, lat, lng
		}
	}
	if s := r.v.Get("radiusKm"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && slices.Contains(Radii, n) {
			q.RadiusKm = n
		} else {
			r.bad["radiusKm"] = "Choose 2, 5, 10 or 25 km."
		}
	}
	if s := r.v.Get("sort"); s != "" {
		if domain.In(s, domain.Sorts) {
			q.Sort = s
		} else {
			r.bad["sort"] = "Unknown sort."
		}
	}
}

// filters reads every filter of section 21.4 F.
func (r *params) filters(f *Filters) {
	f.Category = r.enumOne("category", domain.Categories)
	f.RentMinPaise, f.RentMaxPaise = r.money("rentMinPaise"), r.money("rentMaxPaise")
	f.BHK = r.enumMany("bhk", domain.BHKTypes)
	f.Sharing = r.enumMany("sharing", domain.SharingTypes)
	f.Furnishing = r.enumMany("furnishing", domain.Furnishings)
	f.Preferences = r.enumMany("preferences", domain.TenantPreferences)
	f.Gender = r.enumOne("gender", domain.Genders)
	f.Publishers = r.enumMany("publishers", domain.Roles)
	f.Meals = r.enumMany("meals", domain.MealTypes)
	f.Diet = r.enumOne("diet", domain.DietTypes)
	f.Flags = r.enumMany("flags", domain.FilterFlags)
	f.MaxMoveInPaise, f.MaxDepositPaise = r.money("maxMoveInPaise"), r.money("maxDepositPaise")
	f.AreaMinSqft, f.AreaMaxSqft = r.area("areaMinSqft"), r.area("areaMaxSqft")
	f.AvailableBy = r.date("availableBy")
}

// date reads a calendar date (YYYY-MM-DD).
func (r *params) date(key string) *string {
	s := r.v.Get(key)
	if s == "" {
		return nil
	}
	d, err := time.Parse(time.DateOnly, s)
	if err != nil || d.Year() < 2020 || d.Year() > 2100 {
		r.bad[key] = "Invalid date."
		return nil
	}
	s = d.Format(time.DateOnly)
	return &s
}

func (r *params) enumOne(key string, set []string) *string {
	s := r.v.Get(key)
	if s == "" {
		return nil
	}
	if !domain.In(s, set) {
		r.bad[key] = "Unknown value."
		return nil
	}
	return &s
}

// enumMany reads a comma-separated list, without repeats.
func (r *params) enumMany(key string, set []string) []string {
	var out []string
	for _, s := range strings.Split(r.v.Get(key), ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		if !domain.In(s, set) {
			r.bad[key] = "Unknown value."
			return nil
		}
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func (r *params) money(key string) *int64 {
	s := r.v.Get(key)
	if s == "" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > domain.MaxMoneyPaise {
		r.bad[key] = "Invalid amount."
		return nil
	}
	return &n
}

func (r *params) area(key string) *int {
	s := r.v.Get(key)
	if s == "" {
		return nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > 1_000_000 {
		r.bad[key] = "Invalid area."
		return nil
	}
	return &n
}

// centre is the point distances are measured from, if any.
func (q *Query) centre() (lat, lng float64, ok bool) {
	switch {
	case q.NearMe:
		return q.Lat, q.Lng, true
	case q.Place != nil && (q.Place.Lat != 0 || q.Place.Lng != 0):
		return q.Place.Lat, q.Place.Lng, true
	}
	return 0, 0, false
}

// radiusApplies: a state, city or district search covers all of it; other
// places use the radius.
func (q *Query) radiusApplies() bool {
	return q.NearMe || (q.Place != nil && !wholeArea(q.Place.Kind))
}

func wholeArea(kind string) bool { return kind == "state" || kind == "city" || kind == "district" }

// key is the snapshot key of the normalised query and the city's version.
func (q *Query) key(version int64) string {
	b, _ := json.Marshal(struct {
		P  string
		N  bool
		La string
		Lo string
		R  int
		S  string
		F  Filters
		V  int64
	}{q.PlaceID, q.NearMe, fmt.Sprintf("%.3f", q.Lat), fmt.Sprintf("%.3f", q.Lng), q.RadiusKm, q.Sort, q.Filters, version})
	h := sha256.Sum256(b)
	return "snap:" + hex.EncodeToString(h[:16])
}

// cityKey picks the version counter: the place's city, else all of India.
func (q *Query) cityKey() string {
	if q.Place != nil && q.Place.CityID != "" {
		return q.Place.CityID
	}
	return ""
}

// sqlBuilder collects WHERE clauses with numbered parameters.
type sqlBuilder struct {
	where []string
	args  []any
}

func (b *sqlBuilder) arg(v any) string {
	b.args = append(b.args, v)
	return "$" + strconv.Itoa(len(b.args))
}

func (b *sqlBuilder) add(clause string) { b.where = append(b.where, clause) }

// build returns the candidate query: filters first (every filter has an
// index), then the chosen sort, ties by listing ID (section 21.4 C/E).
func (q *Query) build(st *settings.Snapshot, now time.Time, limit int) (string, []any) {
	p := q.prepare()
	order := q.order(p, st, now)
	// The IDs are read as they are stored. Written as listing_id::text, the
	// conversion ran for every matching row before the sort, not for the
	// 1,050 kept: a quarter of a whole-state ranking (12.3 ms against 9.3 ms
	// for 20,000 rows).
	sql := `SELECT listing_id, duplicate_group FROM search.listing_search` + p.b.whereSQL() +
		` ORDER BY ` + order + ` LIMIT ` + strconv.Itoa(limit)
	return sql, p.b.args
}

// prepared is a query's filters and, when it has one, its centre.
type prepared struct {
	b         *sqlBuilder
	lat, lng  float64
	hasCentre bool
	// cityCentre: the centre is the searched city's own centre, whose
	// distance each listing stores (city_dist_m).
	cityCentre bool
	point      string // the centre as SQL, once a clause uses it
}

// centreSQL is the centre as SQL. Its parameters are added only when a
// clause uses it: PostgreSQL refuses a parameter no clause uses (a city
// search sorted by rent has a centre but no distance).
func (p *prepared) centreSQL() string {
	if p.point == "" {
		p.point = fmt.Sprintf("ST_SetSRID(ST_MakePoint(%s, %s), 4326)::geography", p.b.arg(p.lng), p.b.arg(p.lat))
	}
	return p.point
}

// distSQL is the sphere distance to the centre (within a few metres of the
// spheroid at city scale and several times cheaper per row).
func (p *prepared) distSQL() string {
	if !p.hasCentre {
		return "NULL::float8" // a place with no known position
	}
	live := "ST_Distance(location, " + p.centreSQL() + ", false)"
	if p.cityCentre {
		// The same distance, stored when the listing was written; computed
		// here only for a listing stored before its city had a centre.
		return "coalesce(city_dist_m, " + live + ")"
	}
	return live
}

func (b *sqlBuilder) whereSQL() string {
	if len(b.where) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(b.where, " AND ")
}

// prepare adds the place, radius and filter clauses.
func (q *Query) prepare() *prepared { return q.prepareWith(&sqlBuilder{}) }

// predicate is the query's place, radius and filters as one SQL condition,
// its parameters added to b, so many queries can be checked in one
// statement (saved-search alerts).
func (q *Query) predicate(b *sqlBuilder) string {
	start := len(b.where)
	q.prepareWith(b)
	clause := strings.Join(b.where[start:], " AND ")
	b.where = b.where[:start]
	if clause == "" {
		return "true"
	}
	return "(" + clause + ")"
}

func (q *Query) prepareWith(b *sqlBuilder) *prepared {
	lat, lng, hasCentre := q.centre()
	p := &prepared{b: b, lat: lat, lng: lng, hasCentre: hasCentre,
		cityCentre: hasCentre && !q.NearMe && q.Place != nil && q.Place.Kind == "city"}
	if q.Place != nil {
		if q.Place.Kind == "city" && q.Place.CityID != "" {
			b.add("city_id = " + b.arg(q.Place.CityID))
		}
		// A state is its own rows (index ls_state_published).
		if q.Place.Kind == "state" {
			b.add("state_id = " + b.arg(q.Place.ID))
		}
		// A district is exactly its PIN codes (India Post directory).
		if q.Place.Kind == "district" {
			b.add("pincode = ANY (" + b.arg(nonEmpty(q.Place.Pincodes)) + ")")
		}
		// A PIN code or area with no known position is searched by its PIN
		// code, never across all of India.
		if (q.Place.Kind == "pincode" || q.Place.Kind == "area") && !hasCentre && q.Place.Pincode != nil {
			b.add("pincode = " + b.arg(*q.Place.Pincode))
		}
	}
	if hasCentre && q.radiusApplies() {
		b.add(fmt.Sprintf("ST_DWithin(location, %s, %s)", p.centreSQL(), b.arg(float64(q.RadiusKm)*1000)))
	}
	b.filters(q.Filters)
	return p
}

// filters adds a clause per chosen filter (section 21.4 F); every one is
// answered by an index of search.listing_search.
func (b *sqlBuilder) filters(f Filters) {
	if f.Category != nil {
		b.add("category = " + b.arg(*f.Category))
	}
	b.rent(f.RentMinPaise, f.RentMaxPaise)
	b.attributes(f)
	b.flags(f.Flags)
	if f.MaxMoveInPaise != nil {
		b.add("move_in_paise <= " + b.arg(*f.MaxMoveInPaise))
	}
	if f.MaxDepositPaise != nil {
		b.add("deposit_paise <= " + b.arg(*f.MaxDepositPaise))
	}
	if f.AreaMinSqft != nil {
		b.add("area_sqft >= " + b.arg(*f.AreaMinSqft))
	}
	if f.AreaMaxSqft != nil {
		b.add("area_sqft <= " + b.arg(*f.AreaMaxSqft))
	}
	// Homes whose move-in date is not stated are left out, like any missing
	// value a filter asks for.
	if f.AvailableBy != nil {
		b.add("available_from <= " + b.arg(*f.AvailableBy) + "::date")
	}
}

// rent: a PG / hostel matches when any option with free beds fits.
func (b *sqlBuilder) rent(minPaise, maxPaise *int64) {
	if minPaise == nil && maxPaise == nil {
		return
	}
	lo, hi := int64(0), int64(math.MaxInt64)
	if minPaise != nil {
		lo = *minPaise
	}
	if maxPaise != nil {
		hi = *maxPaise
	}
	a, c := b.arg(lo), b.arg(hi)
	// Equivalent to "the rent or any option's rent is in range": the stored
	// lowest and highest rents rule most listings out cheaply, and the
	// per-option check runs only for listings with options.
	b.add(fmt.Sprintf("rent_low <= %s AND rent_high >= %s", c, a))
	b.add(fmt.Sprintf("(rent_paise BETWEEN %s AND %s OR cardinality(option_rents) > 0 AND EXISTS (SELECT 1 FROM unnest(option_rents) o WHERE o BETWEEN %s AND %s))",
		a, c, a, c))
}

// attributes: room type, sharing, furnishing, who can stay, gender,
// publisher, meals and diet.
func (b *sqlBuilder) attributes(f Filters) {
	if len(f.BHK) > 0 {
		b.add("bhk = ANY (" + b.arg(f.BHK) + ")")
	}
	if len(f.Sharing) > 0 {
		b.add("sharing && " + b.arg(f.Sharing))
	}
	if len(f.Furnishing) > 0 {
		b.add("furnishing = ANY (" + b.arg(f.Furnishing) + ")")
	}
	if len(f.Preferences) > 0 {
		b.add("preferences && " + b.arg(f.Preferences))
	}
	if f.Gender != nil && *f.Gender != "any" {
		b.add("(gender = " + b.arg(*f.Gender) + " OR gender = 'any' OR gender IS NULL AND category NOT IN ('pg', 'hostel', 'roommate'))")
	}
	if len(f.Publishers) > 0 {
		b.add("publisher_role = ANY (" + b.arg(f.Publishers) + ")")
	}
	if len(f.Meals) > 0 {
		b.add("meals @> " + b.arg(f.Meals))
	}
	if f.Diet != nil {
		b.add("(diet = " + b.arg(*f.Diet) + " OR diet = 'both')")
	}
}

// flags: two flags are columns, the rest one array containment.
func (b *sqlBuilder) flags(list []string) {
	var flags []string
	for _, fl := range list {
		switch fl {
		case "rating4Plus":
			b.add("rating_count >= 3 AND rating_avg >= 4")
		case "recentlyConfirmed":
			b.add("NOT not_confirmed")
		default:
			flags = append(flags, fl)
		}
	}
	if len(flags) > 0 {
		b.add("flags @> " + b.arg(flags))
	}
}

func (q *Query) order(p *prepared, st *settings.Snapshot, now time.Time) string {
	switch q.Sort {
	case "nearest":
		return p.distSQL() + " ASC, listing_id"
	case "farthest":
		return p.distSQL() + " DESC, listing_id"
	case "rentLowToHigh":
		return "rent_paise ASC NULLS LAST, listing_id"
	case "rentHighToLow":
		return "rent_paise DESC NULLS LAST, listing_id"
	case "newest":
		return "published_at DESC, listing_id"
	case "oldest":
		return "published_at ASC, listing_id"
	case "recentlyUpdated":
		return "updated_at DESC, listing_id"
	case "depositLow":
		return "deposit_paise ASC NULLS LAST, listing_id"
	case "depositHigh":
		return "deposit_paise DESC NULLS LAST, listing_id"
	case "rentPerSqftLow":
		return "rent_per_sqft ASC NULLS LAST, listing_id"
	case "rentPerSqftHigh":
		return "rent_per_sqft DESC NULLS LAST, listing_id"
	case "areaLargest":
		return "area_sqft DESC NULLS LAST, listing_id"
	case "areaSmallest":
		return "area_sqft ASC NULLS LAST, listing_id"
	case "availableSoonest":
		return "available_from ASC NULLS LAST, listing_id"
	case "highestRated":
		return "(rating_count >= 3) DESC, rating_avg DESC, rating_count DESC, listing_id"
	case "mostReviewed":
		return "rating_count DESC, listing_id"
	case "mostComplete":
		return "photo_count DESC, strength_pct DESC, listing_id"
	}
	return q.bestMatchScore(p, st, now) + " DESC, listing_id"
}

// bestWeights are the Super Admin's Best Match weights (section 21.4 D).
type bestWeights struct{ relevance, distance, budget, freshness, quality float64 }

func weightsOf(st *settings.Snapshot) bestWeights {
	return bestWeights{
		relevance: float64(st.Int(settings.WeightRelevance)) / 100,
		distance:  float64(st.Int(settings.WeightDistance)) / 100,
		budget:    float64(st.Int(settings.WeightBudget)) / 100,
		freshness: float64(st.Int(settings.WeightFreshness)) / 100,
		quality:   float64(st.Int(settings.WeightQuality)) / 100,
	}
}

// Freshness decays to 0 over 30 days; city-wide distance over 25 km.
const (
	freshWindowSeconds = 2592000
	wholeAreaMetres    = 25000
)

// bestMatchScore is the Best Match score (section 21.4 D): weighted parts,
// each 0 to 1. Featured listings are never part of it.
func (q *Query) bestMatchScore(p *prepared, st *settings.Snapshot, now time.Time) string {
	b := p.b
	w := weightsOf(st)
	wR, wD, wB, wF, wQ := w.relevance, w.distance, w.budget, w.freshness, w.quality
	relevance := "0.5"
	if q.Place != nil {
		switch {
		case q.Place.LocalityID != "":
			// The locality itself, then its PIN codes, then matching words.
			relevance = fmt.Sprintf("CASE WHEN locality_id = %s THEN 1 ELSE greatest(0.3, "+
				"CASE WHEN pincode = ANY (%s) THEN 0.8 ELSE 0 END, word_similarity(%s, keywords)) END",
				b.arg(q.Place.LocalityID), b.arg(nonEmpty(q.Place.Pincodes)), b.arg(strings.ToLower(q.Place.Name)))
		case q.Place.Kind == "pincode" && q.Place.Pincode != nil:
			relevance = fmt.Sprintf("CASE WHEN pincode = %s THEN 1 ELSE 0.5 END", b.arg(*q.Place.Pincode))
		case q.Place.Kind == "area" && q.Place.Pincode != nil:
			// A post office's area: its PIN code, then matching words.
			relevance = fmt.Sprintf("CASE WHEN pincode = %s THEN 1 ELSE greatest(0.3, word_similarity(%s, keywords)) END",
				b.arg(*q.Place.Pincode), b.arg(strings.ToLower(q.Place.Name)))
		case wholeArea(q.Place.Kind):
			// Every listing in the area matches it equally; distance
			// from the centre and the other parts decide the order.
			relevance = "1"
		default:
			relevance = fmt.Sprintf("greatest(0.5, word_similarity(%s, keywords))", b.arg(strings.ToLower(q.Place.Name)))
		}
	}
	distance := "0.5"
	if p.hasCentre {
		radius := float64(q.RadiusKm) * 1000
		if !q.radiusApplies() {
			radius = wholeAreaMetres
		}
		distance = fmt.Sprintf("greatest(0, 1 - %s / %s)", p.distSQL(), b.arg(radius))
	}
	budget := "1"
	nowArg := b.arg(now)
	// The score is computed per candidate row in float8: numeric arithmetic
	// is several times slower and these 0-to-1 weights need no exact decimals.
	// Newer and recently confirmed listings score higher, decaying over 30 days.
	freshness := fmt.Sprintf("greatest(0, 1 - date_part('epoch', %s::timestamptz - fresh_at) / %d)", nowArg, freshWindowSeconds)
	// Stored per listing (migration 00007): the same expression, computed once.
	quality := "quality_score"
	score := fmt.Sprintf("(%g::float8 * (%s)::float8 + %g::float8 * (%s)::float8 + %g::float8 * %s + %g::float8 * %s + %g::float8 * %s"+
		" - CASE WHEN not_confirmed THEN 0.15::float8 ELSE 0 END)",
		wR, relevance, wD, distance, wB, budget, wF, freshness, wQ, quality)
	return score
}

func nonEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// Cursor is a position in a ranked snapshot.
type Cursor struct {
	Key    string `json:"k"`
	Offset int    `json:"o"`
}

// Encode returns the cursor as the opaque text the app sends back.
func (c Cursor) Encode() string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeCursor reads a cursor the app sent back and rejects anything that
// is not one.
func DecodeCursor(s string) (Cursor, error) {
	var c Cursor
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) > 256 || json.Unmarshal(b, &c) != nil || !strings.HasPrefix(c.Key, "snap:") || c.Offset < 0 || c.Offset > MaxCandidates {
		return Cursor{}, apperr.Field("cursor", "Invalid cursor.")
	}
	return c, nil
}

// CandidateSQL is the candidate query for q, for EXPLAIN in performance checks
// and operator diagnostics.
func (q *Query) CandidateSQL(st *settings.Snapshot, now time.Time) (string, []any) {
	return q.build(st, now, MaxCandidates+50)
}
