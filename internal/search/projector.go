// Package search is the search engine of section 21.4: the listing_search
// read model, filters, the 18 sorts, Best Match, ranked snapshots in Redis
// for stable infinite scroll, counts, helpers, voice-query parsing, recent
// and saved searches with alerts.
package search

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/platform/kv"
)

// Row is a Live listing as search needs it.
type Row struct {
	ListingID      string
	PublisherID    string
	PublisherRole  string
	Content        *domain.Content
	CityID         string
	City           string
	StateID        string // catalog.StateID of the listing's state, or ""
	LocalityID     string
	Lat, Lng       float64
	LocationExact  bool
	RatingAvg      float64
	RatingCount    int
	StrengthPct    int
	PublishedAt    time.Time
	UpdatedAt      time.Time  // last meaningful update
	ConfirmedAt    *time.Time // last "still available" confirmation
	NotConfirmed   bool
	FeaturedUntil  *time.Time
	DuplicateGroup *string
	CoverKey       string // public CDN object key of the cover, or ""
	CoverBlurHash  string
	PhotoCount     int
}

// Card is the free preview stored with the row (BR-10): nothing else.
type Card struct {
	Name             string `json:"name"`
	Category         string `json:"category"`
	PublisherRole    string `json:"publisherRole"`
	City             string `json:"city"`
	CoverKey         string `json:"coverKey,omitempty"`
	CoverBlurHash    string `json:"coverBlurHash,omitempty"`
	RentPaise        *int64 `json:"rentPaise"`
	RentIsFrom       bool   `json:"rentIsFrom"`
	LockedPhotoCount int    `json:"lockedPhotoCount"`
}

// Changes collects the cities whose results changed, so their snapshots are
// invalidated after the transaction commits (1-second freshness). Any change,
// in a curated city or not, invalidates the searches not tied to one city
// (states, districts, PIN codes, Near me).
type Changes struct {
	cities []string
	any    bool
}

func (c *Changes) touch(city string) {
	c.any = true
	if city != "" && !slices.Contains(c.cities, city) {
		c.cities = append(c.cities, city)
	}
}

// Publish bumps each changed city's version; snapshots of older versions are
// never served again. Call after commit.
//
// A bump Redis does not take (an outage) is kept and tried again until it
// goes through. Dropped, it would let pages ranked before the change be
// served again once Redis is back, until they expire.
func (c *Changes) Publish(ctx context.Context, store *kv.Store) {
	ctx = context.WithoutCancel(ctx)
	for _, city := range c.cities {
		bump(ctx, store, versionKey(city))
	}
	if c.any {
		bump(ctx, store, versionKey(""))
	}
}

func bump(ctx context.Context, store *kv.Store, key string) {
	if _, err := store.Incr(ctx, key); err != nil {
		lateBumps.add(store, key, err)
	}
}

// lateBumps are the version bumps Redis did not take: per store, the keys
// still to bump and one goroutine trying them again. At most one goroutine
// per store and one entry per city, however long the outage.
var lateBumps = &bumpRetry{stores: map[*kv.Store]*pendingBumps{}}

// bumpRetryDelays are the waits before each new try (the last one repeats).
// The first is longer than the store's own pause after an outage.
var bumpRetryDelays = []time.Duration{3 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}

type bumpRetry struct {
	mu     sync.Mutex
	seq    uint64
	stores map[*kv.Store]*pendingBumps
}

type pendingBumps struct {
	keys map[string]uint64 // key -> when it was last asked for (seq)
	// until: by then every page ranked before these changes has expired by
	// itself, and the bumps are no longer needed.
	until time.Time
}

func (b *bumpRetry) add(store *kv.Store, key string, cause error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.stores[store]
	if p == nil {
		p = &pendingBumps{keys: map[string]uint64{}}
		b.stores[store] = p
		slog.Warn("search cache version not bumped, will retry", "key", key, "err", cause)
		go b.retry(store)
	}
	b.seq++
	p.keys[key] = b.seq
	p.until = time.Now().Add(snapshotTTL)
}

func (b *bumpRetry) retry(store *kv.Store) {
	for try := 0; ; try++ {
		time.Sleep(bumpRetryDelays[min(try, len(bumpRetryDelays)-1)])
		if b.flush(store) {
			return
		}
	}
}

// flush tries the store's pending bumps once. It reports whether none is
// left: all done, or no longer needed.
func (b *bumpRetry) flush(store *kv.Store) bool {
	b.mu.Lock()
	p := b.stores[store]
	if p == nil {
		b.mu.Unlock()
		return true
	}
	todo := maps.Clone(p.keys)
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := map[string]uint64{}
	for key, seq := range todo {
		if _, err := store.Incr(ctx, key); err != nil {
			break // still down: the rest would fail the same way
		}
		done[key] = seq
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	for key, seq := range done {
		// A change that arrived meanwhile asked for a newer bump: keep it.
		if p.keys[key] == seq {
			delete(p.keys, key)
		}
	}
	switch {
	case len(p.keys) == 0:
		slog.Info("search cache versions bumped after retry", "keys", len(done))
	case time.Now().After(p.until):
		slog.Warn("search cache versions not bumped; the older pages have expired by now", "keys", len(p.keys))
	default:
		return false
	}
	delete(b.stores, store)
	return true
}

func versionKey(city string) string {
	if city == "" {
		return "search:v:all"
	}
	return "search:v:" + city
}

// Project writes (or replaces) a listing's search row inside tx.
func Project(ctx context.Context, tx pgx.Tx, ch *Changes, r Row) error {
	c := r.Content
	rent := c.DisplayRentPaise()
	deposit := c.DisplayDepositPaise()
	var optionRents []int64
	var sharing []string
	for _, o := range c.RoomOptions {
		if o.AvailableBeds > 0 && o.RentPaise != nil {
			optionRents = append(optionRents, *o.RentPaise)
			if o.Sharing != nil && !slices.Contains(sharing, *o.Sharing) {
				sharing = append(sharing, *o.Sharing)
			}
		}
	}
	if optionRents == nil {
		optionRents = []int64{}
	}
	if sharing == nil {
		sharing = []string{}
	}
	moveIn := domain.ComputeMoveIn(c, r.PublisherRole, nil).Total()
	card := Card{
		Name: c.Name, Category: c.CategoryOr(), PublisherRole: r.PublisherRole, City: r.City,
		CoverKey: r.CoverKey, CoverBlurHash: r.CoverBlurHash, RentPaise: rent, RentIsFrom: c.HasRoomOptions(),
		LockedPhotoCount: max(r.PhotoCount-1, 0),
	}
	cardJSON, err := json.Marshal(card)
	if err != nil {
		return err
	}
	var availableFrom *time.Time
	if c.Terms.AvailableFrom != nil {
		t := *c.Terms.AvailableFrom
		availableFrom = &t
	}
	_, err = tx.Exec(ctx, `INSERT INTO search.listing_search (listing_id, publisher_id, publisher_role, category, city_id, city,
			locality_id, pincode, location, location_exact, keywords, rent_paise, rent_is_from, option_rents, deposit_paise,
			move_in_paise, area_sqft, bhk, sharing, gender, preferences, furnishing, meals, diet, flags, rating_avg,
			rating_count, photo_count, strength_pct, available_from, published_at, updated_at, not_confirmed,
			featured_until, duplicate_group, card, confirmed_at, city_dist_m, state_id)
		VALUES ($1, $2, $3, $4, nullif($5, '')::uuid, $6, nullif($7, '')::uuid, $8,
			ST_SetSRID(ST_MakePoint($9, $10), 4326)::geography, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21,
			$22, $23, $24, $25, $26, $27, $28, $29, $30, ($31::timestamptz AT TIME ZONE 'Asia/Kolkata')::date, $32, $33, $34,
			$35, $36, $37, $38,
			-- Distance to the city's centre, used by whole-city searches.
			(SELECT ST_Distance(ST_SetSRID(ST_MakePoint($9, $10), 4326)::geography, c.centre, false)
				FROM catalog.cities c WHERE c.id = nullif($5, '')::uuid), $39)
		ON CONFLICT (listing_id) DO UPDATE SET publisher_role = excluded.publisher_role, category = excluded.category,
			city_id = excluded.city_id, city = excluded.city, locality_id = excluded.locality_id, pincode = excluded.pincode,
			location = excluded.location, location_exact = excluded.location_exact, keywords = excluded.keywords,
			rent_paise = excluded.rent_paise, rent_is_from = excluded.rent_is_from, option_rents = excluded.option_rents,
			deposit_paise = excluded.deposit_paise, move_in_paise = excluded.move_in_paise, area_sqft = excluded.area_sqft,
			bhk = excluded.bhk, sharing = excluded.sharing, gender = excluded.gender, preferences = excluded.preferences,
			furnishing = excluded.furnishing, meals = excluded.meals, diet = excluded.diet, flags = excluded.flags,
			rating_avg = excluded.rating_avg, rating_count = excluded.rating_count, photo_count = excluded.photo_count,
			strength_pct = excluded.strength_pct, available_from = excluded.available_from, published_at = excluded.published_at,
			updated_at = excluded.updated_at, not_confirmed = excluded.not_confirmed, featured_until = excluded.featured_until,
			duplicate_group = excluded.duplicate_group, card = excluded.card, confirmed_at = excluded.confirmed_at,
			city_dist_m = excluded.city_dist_m, state_id = excluded.state_id`,
		r.ListingID, r.PublisherID, r.PublisherRole, c.CategoryOr(), r.CityID, r.City,
		r.LocalityID, c.Address.Pincode, r.Lng, r.Lat, r.LocationExact, keywords(c), rent, c.HasRoomOptions(),
		optionRents, deposit, moveIn, c.Specs.AreaSqft, c.Specs.BHK, sharing, c.Rules.Gender, nonNil(c.Rules.WhoCanStay),
		c.Furnishing, nonNil(c.Food.Meals), c.Food.Diet, Flags(c, r.PublisherRole), r.RatingAvg, r.RatingCount,
		r.PhotoCount, r.StrengthPct, availableFrom, r.PublishedAt, r.UpdatedAt, r.NotConfirmed, r.FeaturedUntil,
		r.DuplicateGroup, cardJSON, r.ConfirmedAt, r.StateID)
	if err == nil {
		ch.touch(r.CityID)
	}
	return err
}

// Remove takes a listing out of search inside tx.
func Remove(ctx context.Context, tx pgx.Tx, ch *Changes, listingID string) error {
	var city *string
	err := tx.QueryRow(ctx, `DELETE FROM search.listing_search WHERE listing_id = $1 RETURNING city_id::text`, listingID).Scan(&city)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err == nil {
		ch.touch(deref(city))
	}
	return err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// keywords is the text that relevance matches: keyword, aliases, locality and
// name (section 21.4 D).
func keywords(c *domain.Content) string {
	parts := append([]string{c.Keyword, c.Address.Locality, c.Name, c.Address.Landmark}, c.Aliases...)
	// Nearby places count towards relevance (section 21.4 D).
	for _, n := range c.Nearby {
		parts = append(parts, n.Name)
	}
	return strings.ToLower(strings.Join(parts, " | "))
}

// nearBands are the distance bands that count as 'near' for the nearby filters.
var nearBands = []string{"under500m", "km05to1", "km1to2"}

// Flags are the yes / no filters a listing satisfies (section 21.4 F).
// rating4Plus and recentlyConfirmed depend on live numbers and are filtered
// from their own columns instead.
func Flags(c *domain.Content, publisherRole string) []string {
	var f []string
	add := func(on bool, flag string) {
		if on {
			f = append(f, flag)
		}
	}
	is := func(b *bool) bool { return b != nil && *b }
	isNot := func(b *bool) bool { return b != nil && !*b }
	food := ""
	if c.Food.Availability != nil {
		food = *c.Food.Availability
	}
	add(food == "included", "foodIncluded")
	add(food == "included" || food == "extraCost", "foodAvailable")
	add(is(c.Rent.ElectricityIncluded), "electricityIncluded")
	add(is(c.Rent.MaintenanceIncluded), "maintenanceIncluded")
	add(publisherRole != "broker" || (c.Rent.BrokeragePaise != nil && *c.Rent.BrokeragePaise == 0), "noBrokerage")
	add(is(c.Rules.UnmarriedCouples), "couplesAllowed")
	add(is(c.Rules.Visitors), "visitorsAllowed")
	add(is(c.Rules.Pets), "petsAllowed")
	add(is(c.Rules.NonVegCooking), "nonVegAllowed")
	add(is(c.Rules.Smoking), "smokingAllowed")
	add(is(c.Gate.Access24h), "access24h")
	add(isNot(c.Rules.OwnerOnPremises), "ownerNotOnPremises")
	attached, ac := slices.Contains(c.Amenities, "attachedWashroom"), slices.Contains(c.Amenities, "ac")
	for _, o := range c.RoomOptions {
		attached = attached || o.AttachedWashroom
		ac = ac || o.AC
	}
	add(attached, "attachedWashroom")
	add(ac, "ac")
	for _, a := range []string{"bikeParking", "carParking", "lift", "powerBackup", "gasPipeline", "wifi", "gated"} {
		add(slices.Contains(c.Amenities, a), a)
	}
	near := map[string]string{"metro": "nearMetro", "railway": "nearRailway", "busStop": "nearBusStop"}
	for _, n := range c.Nearby {
		if flag, ok := near[n.Category]; ok && slices.Contains(nearBands, n.Band) && !slices.Contains(f, flag) {
			f = append(f, flag)
		}
	}
	if f == nil {
		f = []string{}
	}
	return f
}
