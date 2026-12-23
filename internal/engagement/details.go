// Package engagement is the tenant side: listing details shaped by
// entitlement (ACCESS), Show number, favourites, compare, recently viewed,
// Tag and leads (TAG), reviews, reports and the publisher dashboards (DASH).
package engagement

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/billing"
	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/identity"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/search"
)

// Service is the engagement module: listing details, Show number, Tag, leads,
// reviews, reports and the dashboards.
type Service struct {
	d        *core.Deps
	ids      *identity.Service
	ent      *billing.Entitlements
	listings *listing.Service
	search   *search.Service
}

// New builds the engagement module and registers what it does when an
// account is closed.
func New(d *core.Deps, ident *identity.Service, ent *billing.Entitlements, listings *listing.Service, srch *search.Service) *Service {
	s := &Service{d: d, ids: ident, ent: ent, listings: listings, search: srch}
	ident.OnClose(s.closeAccount)
	return s
}

// Details is the full listing for a subscribed tenant or its publisher
// (bm_api detailsFromJson).
type Details struct {
	Preview           search.Preview   `json:"preview"`
	Content           domain.Content   `json:"content"`
	Signals           Signals          `json:"signals"`
	Publisher         PublisherID      `json:"publisher"`
	MoveInCost        domain.MoveIn    `json:"moveInCost"`
	StrengthPct       int              `json:"strengthPct"`
	Reviews           []Review         `json:"reviews"`
	AlsoListedBy      []search.Preview `json:"alsoListedBy"`
	LocationExact     bool             `json:"locationExact"`
	DistanceKm        *float64         `json:"distanceKm"`
	MyTag             *Tag             `json:"myTag"`
	MyReview          *Review          `json:"myReview"`
	ViewerIsPublisher bool             `json:"viewerIsPublisher"`
}

// Signals are honest signals from real data only (BR-28).
type Signals struct {
	PublishedAt       time.Time `json:"publishedAt"`
	UpdatedAt         time.Time `json:"updatedAt"`
	ViewedToday       *int      `json:"viewedToday"`
	SavedBy           *int      `json:"savedBy"`
	BelowTypicalRent  bool      `json:"belowTypicalRent"`
	RecentlyConfirmed *bool     `json:"recentlyConfirmed"`
}

// PublisherID is the publisher identity shown to subscribers: first name and
// last initial, badge, member since, WhatsApp verified (BR-11).
type PublisherID struct {
	DisplayName      string    `json:"displayName"`
	Role             string    `json:"role"`
	MemberSince      time.Time `json:"memberSince"`
	WhatsAppVerified bool      `json:"whatsappVerified"`
	IDVerified       bool      `json:"idVerified"` // 'Verified ID' badge (MOD-05)
}

// DisplayName is the first name and last initial: "Asha K."
func DisplayName(full string) string {
	parts := strings.Fields(full)
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	last := []rune(parts[len(parts)-1])
	return parts[0] + " " + strings.ToUpper(string(last[0])) + "."
}

// preview builds the free preview of a listing. A listing out of search
// shows no cover (covers are public only while Live).
func (s *Service) preview(ctx context.Context, l *listing.Listing) (search.Preview, error) {
	cards, err := s.search.Cards(ctx, []string{l.ID})
	if err != nil {
		return search.Preview{}, err
	}
	if c, ok := cards[l.ID]; ok {
		return c, nil
	}
	c := search.Card{Name: l.Content.Name, Category: l.Content.CategoryOr(), PublisherRole: l.PublisherRole,
		City: firstNonEmpty(l.City, l.Content.Address.City), RentPaise: l.Content.DisplayRentPaise(),
		RentIsFrom: l.Content.HasRoomOptions(), LockedPhotoCount: max(len(l.Content.Photos)-1, 0)}
	return s.search.PreviewOf(l.ID, c, l.RatingAvg, l.RatingCount, false), nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// View is the answer of GET /v1/listings/{id}: the free preview, or the full
// listing with an active tenant plan or for its own publisher (ACCESS-01/02).
func (s *Service) View(ctx context.Context, id string) (map[string]any, error) {
	if !ids.Valid(id) {
		return nil, apperr.New(apperr.NotFound)
	}
	p, signedIn := auth.From(ctx)
	// Guests and tenants without a plan see the free preview only (BR-10):
	// the stored card of a Live listing, read in one query. The read model
	// holds Live listings only, changed in the same transaction as the status.
	plan := false
	if signedIn && p.Role == "tenant" {
		active, err := s.ent.Active(ctx, s.d.Pool, p.UserID, "tenant")
		if err != nil {
			return nil, err
		}
		plan = active
	}
	if (!signedIn || p.Role == "tenant") && !plan {
		cards, err := s.search.Cards(ctx, []string{id})
		if err != nil {
			return nil, err
		}
		if pv, ok := cards[id]; ok {
			s.countView(ctx, id, p, signedIn)
			return map[string]any{"access": "preview", "preview": pv}, nil
		}
	}
	l, err := s.listings.Get(ctx, s.d.Pool, id)
	if err != nil {
		return nil, err
	}
	own := signedIn && p.UserID == l.PublisherID
	if !own && !domain.InSearch(l.Status) {
		return nil, apperr.New(apperr.NotFound)
	}
	full := own || plan
	if !full {
		s.countView(ctx, l.ID, p, signedIn)
		pv, err := s.preview(ctx, l)
		if err != nil {
			return nil, err
		}
		return map[string]any{"access": "preview", "preview": pv}, nil
	}
	if !own {
		// A view refused by fair use is not a view: it is counted for the
		// owner only once the details are shown (BR-28).
		if _, ok, err := s.d.KV.Daily(ctx, "fair:views:"+p.UserID, s.d.S().Int(settings.FairDetailViews)); err != nil {
			if !kv.IsDown(err) {
				return nil, err
			}
			// Redis outage: the subscriber still sees the details, uncounted.
		} else if !ok {
			return nil, apperr.New(apperr.FairUseExceeded)
		}
		s.countView(ctx, l.ID, p, signedIn)
		s.rememberView(ctx, p.UserID, l.ID)
	}
	d, err := s.details(ctx, s.d.Pool, l, p, own)
	if err != nil {
		return nil, err
	}
	return map[string]any{"access": "full", "listing": d}, nil
}

// details builds the full view. Only the Show number response carries the
// publisher's number (section 25.1).
func (s *Service) details(ctx context.Context, q db.Querier, l *listing.Listing, viewer auth.Principal, own bool) (*Details, error) {
	pv, err := s.preview(ctx, l)
	if err != nil {
		return nil, err
	}
	c := l.Content
	c.Photos = append([]domain.Photo(nil), l.Content.Photos...)
	if own {
		if err := s.listings.SignPhotos(ctx, q, l.ID, c.Photos); err != nil {
			return nil, err
		}
	} else if c.Photos, err = s.listings.PublicPhotos(ctx, q, l.ID, c.Photos); err != nil {
		return nil, err
	}
	if !c.Address.ShowFullAddress && !own {
		// Locality and landmark only; 'Exact address shared on call' (BR-11).
		c.Address.FullAddress, c.Address.Street, c.Address.FloorLabel, c.Address.Directions = "", "", "", ""
	}
	c.Address.GPS = nil // the point itself is never sent; only 'exact' or 'approximate'
	d := &Details{Preview: pv, Content: c, StrengthPct: l.StrengthPct, LocationExact: l.LocationExact,
		MoveInCost: domain.ComputeMoveIn(&l.Content, l.PublisherRole, nil), ViewerIsPublisher: own,
		Reviews: []Review{}, AlsoListedBy: []search.Preview{}}
	var name string
	var since time.Time
	var verified, idVerified bool
	if err := q.QueryRow(ctx, `SELECT u.full_name, u.created_at, n.user_id IS NOT NULL,
			EXISTS (SELECT 1 FROM identity.kyc k WHERE k.user_id = u.id AND k.status = 'verified')
		FROM identity.users u LEFT JOIN identity.numbers n ON n.user_id = u.id WHERE u.id = $1`, l.PublisherID).
		Scan(&name, &since, &verified, &idVerified); err != nil {
		return nil, err
	}
	d.Publisher = PublisherID{DisplayName: DisplayName(name), Role: l.PublisherRole,
		MemberSince: time.Date(since.Year(), since.Month(), 1, 0, 0, 0, 0, time.UTC), WhatsAppVerified: verified,
		IDVerified: idVerified}
	if d.Signals, err = s.signals(ctx, q, l); err != nil {
		return nil, err
	}
	if d.Reviews, err = s.listingReviews(ctx, q, l.ID, viewer.UserID); err != nil {
		return nil, err
	}
	if l.DuplicateGroup != nil {
		rows, err := q.Query(ctx, `SELECT listing_id::text FROM search.listing_search WHERE duplicate_group = $1 AND listing_id <> $2 LIMIT 5`,
			*l.DuplicateGroup, l.ID)
		if err != nil {
			return nil, err
		}
		others, err := db.Strings(rows)
		if err != nil {
			return nil, err
		}
		cards, err := s.search.Cards(ctx, others)
		if err != nil {
			return nil, err
		}
		for _, id := range others {
			if c, ok := cards[id]; ok {
				d.AlsoListedBy = append(d.AlsoListedBy, c)
			}
		}
	}
	if viewer.UserID != "" && !own {
		if d.MyTag, err = s.activeTag(ctx, q, viewer.UserID, l.ID); err != nil {
			return nil, err
		}
		for i := range d.Reviews {
			if d.Reviews[i].IsMine {
				r := d.Reviews[i]
				d.MyReview = &r
			}
		}
	}
	return d, nil
}

// signals counts real views and saves, shown only above the thresholds
// (section 7), and compares rent with the locality's typical range.
func (s *Service) signals(ctx context.Context, q db.Querier, l *listing.Listing) (Signals, error) {
	st := s.d.S()
	sig := Signals{PublishedAt: deref(l.PublishedAt, l.CreatedAt), UpdatedAt: l.MeaningfulAt}
	reminder := time.Duration(st.Int(settings.ReminderDays)) * 24 * time.Hour
	if l.LastConfirmedAt != nil {
		recent := s.d.Now().Sub(*l.LastConfirmedAt) <= reminder && l.Status == domain.Live
		sig.RecentlyConfirmed = &recent
	}
	if !st.Bool(settings.FeatureHonestSignals) {
		return sig, nil
	}
	var viewed, saved int
	if err := q.QueryRow(ctx, `SELECT coalesce((SELECT unique_viewers FROM analytics.daily_stats WHERE listing_id = $1 AND day = $2), 0),
			(SELECT count(*) FROM engagement.favourites WHERE listing_id = $1)`, l.ID, ist.Date(s.d.Now())).Scan(&viewed, &saved); err != nil {
		return sig, err
	}
	if viewed >= st.Int(settings.SignalMinViewers) {
		sig.ViewedToday = &viewed
	}
	if saved >= st.Int(settings.SignalMinSaves) {
		sig.SavedBy = &saved
	}
	if rent := l.Content.DisplayRentPaise(); rent != nil && l.LocalityID != nil {
		var p25 *float64
		var n int
		if err := q.QueryRow(ctx, `SELECT percentile_cont(0.25) WITHIN GROUP (ORDER BY rent_paise), count(*)
			FROM search.listing_search WHERE locality_id = $1 AND category = $2 AND rent_paise IS NOT NULL`,
			*l.LocalityID, l.Content.CategoryOr()).Scan(&p25, &n); err != nil {
			return sig, err
		}
		sig.BelowTypicalRent = n >= 5 && p25 != nil && float64(*rent) < *p25
	}
	return sig, nil
}

func deref(t *time.Time, d time.Time) time.Time {
	if t == nil {
		return d
	}
	return *t
}

// countView records a view and a unique viewer for the publisher's counts
// (account ID, or a hash of the app's random install ID; never hardware IDs).
func (s *Service) countView(ctx context.Context, listingID string, p auth.Principal, signedIn bool) {
	viewer := "u:" + p.UserID
	if !signedIn {
		c := httpx.ClientOf(ctx)
		if c.Device == "" {
			viewer = "ip:" + c.IP
		} else {
			viewer = "d:" + c.Device
		}
	}
	h := sha256.Sum256([]byte(viewer))
	var key [16]byte
	copy(key[:], h[:16])
	// Buffered and written in batches: no write or hot-row lock per view.
	s.d.Recorder.View(listingID, ist.Date(s.d.Now()), key)
}

// Count adds to one of a listing's daily counters inside tx.
func Count(ctx context.Context, tx pgx.Tx, listingID string, day time.Time, column string) error {
	switch column {
	case "favourites", "number_taps", "tags":
	default:
		return errors.New("unknown counter")
	}
	_, err := tx.Exec(ctx, `INSERT INTO analytics.daily_stats (listing_id, day, `+column+`) VALUES ($1, $2, 1)
		ON CONFLICT (listing_id, day) DO UPDATE SET `+column+` = daily_stats.`+column+` + 1`, listingID, day)
	return err
}

// viewSlots bounds the background writes of rememberView. Each one waits up
// to two seconds for a database connection; without a bound a busy database
// would leave one waiting goroutine per details view, growing with the very
// load that made it busy.
var viewSlots = make(chan struct{}, 32)

func (s *Service) rememberView(ctx context.Context, userID, listingID string) {
	select {
	case viewSlots <- struct{}{}:
	default:
		return // busy: the history misses one view rather than joining a queue
	}
	go func() {
		defer func() { <-viewSlots }()
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_, err := s.d.Pool.Exec(c, `WITH up AS (
				INSERT INTO engagement.recently_viewed (user_id, listing_id, viewed_at) VALUES ($1, $2, $3)
				ON CONFLICT (user_id, listing_id) DO UPDATE SET viewed_at = excluded.viewed_at)
			DELETE FROM engagement.recently_viewed WHERE user_id = $1 AND listing_id <> $2 AND listing_id NOT IN (
				SELECT listing_id FROM engagement.recently_viewed WHERE user_id = $1 ORDER BY viewed_at DESC LIMIT 29)`,
			userID, listingID, s.d.Now())
		if err != nil {
			slog.Warn("recently viewed not saved", "err", err)
		}
	}()
}

// Show number

// RevealNumber shows the publisher's verified number to a tenant with an
// active plan, counted for fair use and owner analytics (ACCESS-03/04).
func (s *Service) RevealNumber(ctx context.Context, p auth.Principal, listingID string) (map[string]any, error) {
	if p.Role != "tenant" {
		return nil, apperr.New(apperr.Forbidden)
	}
	if err := s.ids.RequireActive(ctx, p.UserID); err != nil {
		return nil, err
	}
	if err := s.d.Limit(ctx, "reveal", s.d.S().Int(settings.RateShowNumber)); err != nil {
		return nil, err
	}
	if ok, err := s.ent.Active(ctx, s.d.Pool, p.UserID, "tenant"); err != nil {
		return nil, err
	} else if !ok {
		return nil, apperr.New(apperr.PlanRequired)
	}
	l, err := s.listings.Get(ctx, s.d.Pool, listingID)
	if err != nil {
		return nil, err
	}
	if !domain.InSearch(l.Status) {
		return nil, apperr.New(apperr.NotFound)
	}
	// WhatsApp goes to the WhatsApp-verified number; calls go to the separate
	// calling number when the publisher verified one (section 6.3).
	number, err := s.ids.VerifiedNumber(ctx, s.d.Pool, l.PublisherID)
	if err != nil {
		return nil, err
	}
	if number == "" {
		return nil, apperr.Msg(apperr.NotFound, "The publisher's number is not available.")
	}
	callNumber, err := s.ids.CallNumber(ctx, s.d.Pool, l.PublisherID)
	if err != nil {
		return nil, err
	}
	limit := s.d.S().Int(settings.FairShowNumber)
	used, ok, err := s.d.KV.Daily(ctx, "fair:reveal:"+p.UserID, limit)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperr.New(apperr.FairUseExceeded)
	}
	now := s.d.Now()
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO engagement.number_reveals (tenant_id, listing_id, revealed_at) VALUES ($1, $2, $3)`,
			p.UserID, l.ID, now); err != nil {
			return err
		}
		return Count(ctx, tx, l.ID, ist.Date(now), "number_taps")
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"phone": "+91" + callNumber, "whatsapp": "+91" + number,
		"bestTimeToCall": l.Content.Terms.CallWindow, "tapsLeftToday": limit - used}, nil
}

// Favourites, compare, recently viewed

func (s *Service) requireTenant(ctx context.Context) (auth.Principal, error) {
	p, err := auth.Require(ctx)
	if err != nil {
		return p, err
	}
	if p.Role != "tenant" {
		return p, apperr.Msg(apperr.Forbidden, "This is for tenants.")
	}
	return p, nil
}

// previews returns previews for listing IDs in order: from search when
// Live, otherwise from the listing itself (no cover).
func (s *Service) previews(ctx context.Context, idList []string) ([]search.Preview, error) {
	cards, err := s.search.Cards(ctx, idList)
	if err != nil {
		return nil, err
	}
	out := make([]search.Preview, 0, len(idList))
	for _, id := range idList {
		if c, ok := cards[id]; ok {
			out = append(out, c)
			continue
		}
		l, err := s.listings.Get(ctx, s.d.Pool, id)
		if err != nil || l.Status == domain.Deleted {
			continue
		}
		pv, err := s.preview(ctx, l)
		if err != nil {
			return nil, err
		}
		out = append(out, pv)
	}
	return out, nil
}

func (s *Service) favouriteIDs(ctx context.Context, userID string) ([]string, error) {
	rows, err := s.d.Pool.Query(ctx, `SELECT f.listing_id::text FROM engagement.favourites f
		JOIN listing.listings l ON l.id = f.listing_id AND l.status <> 'deleted'
		WHERE f.user_id = $1 ORDER BY f.created_at DESC LIMIT 1000`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SetFavourite adds or removes a favourite (free and unlimited, FAV-01).
func (s *Service) SetFavourite(ctx context.Context, p auth.Principal, listingID string, on bool) error {
	if err := s.d.Feature(settings.FeatureFavourites); err != nil {
		return err
	}
	if err := s.d.Limit(ctx, "favourite", 60); err != nil {
		return err
	}
	l, err := s.listings.Get(ctx, s.d.Pool, listingID)
	if err != nil {
		return err
	}
	if !on {
		_, err := s.d.Pool.Exec(ctx, `DELETE FROM engagement.favourites WHERE user_id = $1 AND listing_id = $2`, p.UserID, l.ID)
		return err
	}
	if !domain.InSearch(l.Status) {
		return apperr.New(apperr.NotFound)
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO engagement.favourites (user_id, listing_id, created_at) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
			p.UserID, l.ID, s.d.Now())
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return Count(ctx, tx, l.ID, ist.Date(s.d.Now()), "favourites")
	})
}

// Compare shows up to 3 listings side by side for tenants with a plan (FAV-02).
func (s *Service) Compare(ctx context.Context, p auth.Principal, idList []string) ([]*Details, error) {
	if err := s.d.Feature(settings.FeatureCompare); err != nil {
		return nil, err
	}
	if len(idList) == 0 || len(idList) > 3 {
		return nil, apperr.Field("ids", "Compare 1 to 3 listings.")
	}
	if ok, err := s.ent.Active(ctx, s.d.Pool, p.UserID, "tenant"); err != nil {
		return nil, err
	} else if !ok {
		return nil, apperr.New(apperr.PlanRequired)
	}
	out := []*Details{}
	for _, id := range idList {
		l, err := s.listings.Get(ctx, s.d.Pool, id)
		if apperr.Is(err, apperr.NotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !domain.InSearch(l.Status) {
			continue
		}
		// Each compared listing is a details view for fair use (BR-28),
		// unless it is the caller's own.
		if l.PublisherID != p.UserID {
			if _, ok, err := s.d.KV.Daily(ctx, "fair:views:"+p.UserID, s.d.S().Int(settings.FairDetailViews)); err != nil {
				if !kv.IsDown(err) {
					return nil, err
				}
			} else if !ok {
				return nil, apperr.New(apperr.FairUseExceeded)
			}
		}
		d, err := s.details(ctx, s.d.Pool, l, p, false)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// RecentlyViewed is the last 30 listings viewed, synced to the account.
func (s *Service) RecentlyViewed(ctx context.Context, p auth.Principal) ([]search.Preview, error) {
	rows, err := s.d.Pool.Query(ctx, `SELECT listing_id::text FROM engagement.recently_viewed WHERE user_id = $1 ORDER BY viewed_at DESC LIMIT 30`, p.UserID)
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
	return s.previews(ctx, list)
}

// closeAccount withdraws a closed tenant's leads and removes their reviews,
// favourites and searches (section 3.5).
func (s *Service) closeAccount(ctx context.Context, tx pgx.Tx, userID, _ string) error {
	now := s.d.Now()
	rows, err := tx.Query(ctx, `DELETE FROM engagement.reviews WHERE tenant_id = $1 RETURNING listing_id::text`, userID)
	if err != nil {
		return err
	}
	touched, err := db.Strings(rows)
	if err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM engagement.favourites WHERE user_id = $1`,
		`DELETE FROM engagement.recently_viewed WHERE user_id = $1`,
		`DELETE FROM search.saved_searches WHERE user_id = $1`,
		`DELETE FROM search.recent_searches WHERE user_id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, userID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE engagement.leads SET withdrawn_at = $2, updated_at = $2 WHERE tenant_id = $1 AND withdrawn_at IS NULL`, userID, now); err != nil {
		return err
	}
	ch := &search.Changes{}
	for _, id := range touched {
		if err := s.refreshRating(ctx, tx, ch, id); err != nil {
			return err
		}
	}
	// After the commit: bumped before it, a search in the gap would cache
	// the old rows under the new version.
	db.AfterCommit(tx, func() { ch.Publish(ctx, s.d.KV) })
	return nil
}
