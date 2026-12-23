package listing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/identity"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/search"
)

// View is a listing as its publisher sees it (bm_api publisherListingFromJson).
type View struct {
	ID              string         `json:"id"`
	Content         domain.Content `json:"content"`
	Status          string         `json:"status"`
	StrengthPct     int            `json:"strengthPct"`
	CreatedAt       time.Time      `json:"createdAt"`
	UpdatedAt       time.Time      `json:"updatedAt"`
	StatusNote      *string        `json:"statusNote"`
	PreviousStatus  *string        `json:"previousStatus"`
	PublishedAt     *time.Time     `json:"publishedAt"`
	LastConfirmedAt *time.Time     `json:"lastConfirmedAt"`
	Stats           Stats          `json:"stats"`
	RatingAvg       float64        `json:"ratingAvg"`
	RatingCount     int            `json:"ratingCount"`
	// DocumentsRequested: a moderator asked for documents and the review
	// waits for them (PRIV-03); the app offers "Send documents".
	DocumentsRequested bool `json:"documentsRequested"`
	// DocumentsNote is what the moderator asked for.
	DocumentsNote string `json:"documentsNote,omitempty"`
}

// Stats are counts only (BR-30).
type Stats struct {
	Views         int `json:"views"`
	UniqueViewers int `json:"uniqueViewers"`
	Favourites    int `json:"favourites"`
	NumberTaps    int `json:"numberTaps"`
	Tags          int `json:"tags"`
}

// view builds the publisher's view, with signed URLs for its photos.
func (s *Service) view(ctx context.Context, q db.Querier, l *Listing) (*View, error) {
	vs, err := s.views(ctx, q, []*Listing{l})
	if err != nil {
		return nil, err
	}
	return vs[0], nil
}

type readyPhoto struct {
	key, thumb, blur string
	bytes            int
}

// views builds publisher views for many listings with two queries in all:
// one for their counts and one for their processed photos.
func (s *Service) views(ctx context.Context, q db.Querier, list []*Listing) ([]*View, error) {
	out := make([]*View, len(list))
	idList := make([]string, len(list))
	index := make(map[string]*View, len(list))
	for i, l := range list {
		v := &View{ID: l.ID, Content: l.Content, Status: l.Status, StrengthPct: l.StrengthPct, CreatedAt: l.CreatedAt,
			UpdatedAt: l.UpdatedAt, StatusNote: l.StatusNote, PreviousStatus: l.PreviousStatus, PublishedAt: l.PublishedAt,
			LastConfirmedAt: l.LastConfirmedAt, RatingAvg: l.RatingAvg, RatingCount: l.RatingCount}
		v.Content.Photos = append([]domain.Photo(nil), l.Content.Photos...)
		out[i], idList[i], index[l.ID] = v, l.ID, v
	}
	if len(list) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT listing_id::text, sum(views), sum(unique_viewers), sum(favourites), sum(number_taps), sum(tags)
		FROM analytics.daily_stats WHERE listing_id = ANY ($1::uuid[]) GROUP BY listing_id`, idList)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var st Stats
		if err := rows.Scan(&id, &st.Views, &st.UniqueViewers, &st.Favourites, &st.NumberTaps, &st.Tags); err != nil {
			rows.Close()
			return nil, err
		}
		index[id].Stats = st
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The latest moderation decision of each listing under review.
	drows, err := q.Query(ctx, `SELECT DISTINCT ON (d.listing_id) d.listing_id::text, d.decision,
			trim(BOTH ' .' FROM coalesce(r.label, '') || '. ' || d.message)
		FROM moderation.decisions d LEFT JOIN content.reason_codes r ON r.code = d.reason_code
		WHERE d.listing_id = ANY ($1::uuid[]) ORDER BY d.listing_id, d.at DESC`, idList)
	if err != nil {
		return nil, err
	}
	for drows.Next() {
		var id, decision, note string
		if err := drows.Scan(&id, &decision, &note); err != nil {
			drows.Close()
			return nil, err
		}
		v := index[id]
		v.DocumentsRequested = decision == "askDocuments" && v.Status == domain.PendingReview
		if v.DocumentsRequested {
			v.DocumentsNote = note
		}
	}
	drows.Close()
	if err := drows.Err(); err != nil {
		return nil, err
	}
	ready, err := readyPhotos(ctx, q, idList, false)
	if err != nil {
		return nil, err
	}
	for _, v := range out {
		if err := s.sign(v.Content.Photos, ready); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readyPhotos are the processed photos of the listings. With checkedOnly,
// only those that passed the safety check or a moderator.
func readyPhotos(ctx context.Context, q db.Querier, listingIDs []string, checkedOnly bool) (map[string]readyPhoto, error) {
	rows, err := q.Query(ctx, `SELECT id::text, object_key, coalesce(thumb_key, ''), coalesce(blurhash, ''), bytes FROM media.photos
		WHERE listing_id = ANY ($1::uuid[]) AND state = 'ready' AND object_key IS NOT NULL
			AND (NOT $2 OR safety_status = 'ok')`, listingIDs, checkedOnly)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]readyPhoto{}
	for rows.Next() {
		var id string
		var r readyPhoto
		if err := rows.Scan(&id, &r.key, &r.thumb, &r.blur, &r.bytes); err != nil {
			return nil, err
		}
		m[id] = r
	}
	return m, rows.Err()
}

// sign fills each processed photo's signed URL (10 minutes, SEC-15),
// blur-hash and size. Photos still being checked have no URL yet.
func (s *Service) sign(photos []domain.Photo, ready map[string]readyPhoto) error {
	for i := range photos {
		r, ok := ready[photos[i].ID]
		if !ok {
			continue
		}
		u, err := s.d.Objects.PresignGet(s.d.Cfg.R2PrivateBucket, r.key, s.d.Cfg.PhotoURLTTL)
		if err != nil {
			return err
		}
		blur := r.blur
		photos[i].URL, photos[i].BlurHash, photos[i].Bytes = &u, &blur, r.bytes
		if r.thumb != "" {
			t, err := s.d.Objects.PresignGet(s.d.Cfg.R2PrivateBucket, r.thumb, s.d.Cfg.PhotoURLTTL)
			if err != nil {
				return err
			}
			photos[i].ThumbURL = &t
		}
	}
	return nil
}

// SignPhotos signs one listing's photos, for its publisher and for staff.
func (s *Service) SignPhotos(ctx context.Context, q db.Querier, listingID string, photos []domain.Photo) error {
	if len(photos) == 0 {
		return nil
	}
	ready, err := readyPhotos(ctx, q, []string{listingID}, false)
	if err != nil {
		return err
	}
	return s.sign(photos, ready)
}

// PublicPhotos are the photos of a listing that other people are shown,
// signed: those that passed the safety check or a moderator. A photo added
// to a published listing appears once its check has passed; one that was
// flagged does not appear.
func (s *Service) PublicPhotos(ctx context.Context, q db.Querier, listingID string, photos []domain.Photo) ([]domain.Photo, error) {
	out := []domain.Photo{}
	if len(photos) == 0 {
		return out, nil
	}
	ready, err := readyPhotos(ctx, q, []string{listingID}, true)
	if err != nil {
		return nil, err
	}
	for _, ph := range photos {
		if _, ok := ready[ph.ID]; ok {
			out = append(out, ph)
		}
	}
	return out, s.sign(out, ready)
}

// Mine lists the publisher's listings, newest first.
func (s *Service) Mine(ctx context.Context, p auth.Principal) ([]*View, error) {
	rows, err := s.d.Pool.Query(ctx, selectListing+` WHERE publisher_id = $1 AND status <> 'deleted' ORDER BY created_at DESC LIMIT 500`, p.UserID)
	if err != nil {
		return nil, err
	}
	var list []*Listing
	for rows.Next() {
		l, err := scanListing(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return s.views(ctx, s.d.Pool, list)
}

// One returns one of the publisher's listings.
func (s *Service) One(ctx context.Context, p auth.Principal, id string) (*View, error) {
	l, err := s.Get(ctx, s.d.Pool, id)
	if err != nil {
		return nil, err
	}
	if l.PublisherID != p.UserID || l.Status == domain.Deleted {
		return nil, apperr.New(apperr.NotFound)
	}
	return s.view(ctx, s.d.Pool, l)
}

func (s *Service) canPublish(ctx context.Context, p auth.Principal, category string) error {
	if err := s.ids.RequireActive(ctx, p.UserID); err != nil {
		return err
	}
	if p.Role == "tenant" {
		if err := s.d.Feature(settings.FeatureRoommateListings); err != nil {
			return err
		}
		if category != "" && category != "roommate" {
			return apperr.Field("category", "Tenants can post Room / Roommate listings only.")
		}
	}
	return nil
}

// Create saves a new draft.
func (s *Service) Create(ctx context.Context, p auth.Principal, c domain.Content) (*View, error) {
	if err := s.canPublish(ctx, p, c.CategoryOr()); err != nil {
		return nil, err
	}
	if err := s.d.Limit(ctx, "listing:write", s.d.S().Int(settings.RateWrites)); err != nil {
		return nil, err
	}
	perDay := s.d.S().Int(settings.NewListingsPerDay)
	if _, ok, err := s.d.KV.Daily(ctx, "listing:new:"+p.UserID, perDay); err != nil {
		return nil, err
	} else if !ok {
		return nil, apperr.Msg(apperr.DailyLimit,
			fmt.Sprintf("You can add up to %d new listings a day. You can add more after midnight (IST).", perDay))
	}
	maxPhotos := s.d.S().Int(settings.MaxPhotos)
	domain.Sanitize(&c, maxPhotos)
	c.Photos = nil // photos join a listing only through upload (MEDIA-01)
	now := s.d.Now()
	id := ids.New()
	body, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	var out *View
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO listing.listings (id, publisher_id, publisher_role, category, status, content, name,
				pincode, strength_pct, created_at, updated_at, meaningful_update_at)
			VALUES ($1, $2, $3, $4, 'draft', $5, $6, $7, $8, $9, $9, $9)`,
			id, p.UserID, p.Role, c.Category, body, c.Name, c.Address.Pincode, domain.Strength(&c), now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO listing.history (listing_id, to_status, actor, at) VALUES ($1, 'draft', 'publisher', $2)`, id, now); err != nil {
			return err
		}
		l, err := s.GetForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		out, err = s.view(ctx, tx, l)
		return err
	})
	return out, err
}

// Save stores an edit (section 5.8). On a published listing, edits to the
// category, address, keyword or aliases wait for a new signature; other
// edits apply at once.
func (s *Service) Save(ctx context.Context, p auth.Principal, id string, c domain.Content) (*View, error) {
	if err := s.canPublish(ctx, p, c.CategoryOr()); err != nil {
		return nil, err
	}
	if err := s.d.Limit(ctx, "listing:write", s.d.S().Int(settings.RateWrites)); err != nil {
		return nil, err
	}
	maxPhotos := s.d.S().Int(settings.MaxPhotos)
	domain.Sanitize(&c, maxPhotos)
	var out *View
	ch := &search.Changes{}
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		l, err := s.owned(ctx, tx, id, p.UserID)
		if err != nil {
			return err
		}
		if !domain.CanEdit(l.Status) {
			return apperr.Msg(apperr.Conflict, "This listing cannot be edited now.")
		}
		if err := s.checkPhotos(ctx, tx, l.ID, &c); err != nil {
			return err
		}
		now := s.d.Now()
		published := l.PublishedAt != nil && l.Status != domain.Draft && l.Status != domain.ChangesRequested && l.Status != domain.PendingReview
		if published && domain.NeedsReview(&l.Content, &c) {
			if !slices.Contains([]string{domain.Live, domain.LiveNotConfirmed, domain.PausedNotConfirmed}, l.Status) {
				return apperr.Msg(apperr.Conflict, "Resume the listing before changing its category, address, keyword or aliases.")
			}
			body, err := json.Marshal(c)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE listing.listings SET pending_content = $2, updated_at = $3 WHERE id = $1`, l.ID, body, now); err != nil {
				return err
			}
			// Tenants keep seeing the signed version until the new signature.
			out, err = s.view(ctx, tx, l)
			return err
		}
		// A listing that has been submitted stays complete. The required
		// set was checked when it was signed, and an edit that applies at
		// once must not undo that: remove the last photo or the rent of a
		// listing that is in search or on its way there.
		if l.Status != domain.Draft && l.Status != domain.ChangesRequested {
			if err := s.editAllowed(ctx, tx, l, &c, p.Role, published); err != nil {
				return err
			}
		}
		meaningful := meaningfulChange(&l.Content, &c)
		l.Content, l.PendingContent = c, nil
		l.StrengthPct = domain.Strength(&c)
		body, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if meaningful {
			l.MeaningfulAt = now
		}
		if _, err := tx.Exec(ctx, `UPDATE listing.listings SET content = $2, pending_content = NULL, category = $3, name = $4, pincode = $5,
				strength_pct = $6, updated_at = $7, meaningful_update_at = $8, version = version + 1 WHERE id = $1`,
			l.ID, body, c.Category, c.Name, c.Address.Pincode, l.StrengthPct, now, l.MeaningfulAt); err != nil {
			return err
		}
		l.UpdatedAt = now
		// An edit while waiting for review is checked again, and the
		// auto-live wait starts over (it never goes live on stale checks).
		if l.Status == domain.PendingReview && s.Reviewer != nil {
			if err := s.Reviewer.Enqueue(ctx, tx, l); err != nil {
				return err
			}
		}
		if domain.InSearch(l.Status) {
			if err := s.Sync(ctx, tx, ch, l); err != nil {
				return err
			}
			if err := s.d.Jobs.InsertTx(ctx, tx, CoverSyncArgs{ListingID: l.ID}, nil); err != nil {
				return err
			}
		}
		out, err = s.view(ctx, tx, l)
		return err
	})
	if err == nil {
		ch.Publish(ctx, s.d.KV)
	}
	return out, err
}

// editAllowed checks an edit that applies at once to a submitted listing.
// The content must still be complete. On a published listing it must also
// pass the automatic text checks: no moderator sees this edit before
// tenants do, so wording that would hold a new listing for review (a
// blocked phrase, a phone number in the name) is refused here.
func (s *Service) editAllowed(ctx context.Context, tx pgx.Tx, l *Listing, c *domain.Content, role string, published bool) error {
	fields := map[string]string{}
	for _, issue := range s.submitIssues(ctx, tx, l.ID, c, role) {
		// The date a place became available may lie in the past by now;
		// only a new date is held to the window.
		if issue == "availableFromOutOfRange" && sameTime(l.Content.Terms.AvailableFrom, c.Terms.AvailableFrom) {
			continue
		}
		fields[string(issue)] = "required"
	}
	if len(fields) > 0 {
		return apperr.Fields(fields)
	}
	if !published || s.Reviewer == nil {
		return nil
	}
	flags, err := s.Reviewer.TextFlags(ctx, tx, c)
	if err != nil {
		return err
	}
	if len(flags) > 0 {
		return apperr.Field("text", "Remove phone numbers, links and wording about selling from the name, address and description.")
	}
	return nil
}

func sameTime(a, b *time.Time) bool {
	return (a == nil) == (b == nil) && (a == nil || a.Equal(*b))
}

// meaningfulChange: small edits (description wording, notes) do not move a
// listing up the 'Recently updated' sort (section 21.4 E).
func meaningfulChange(a, b *domain.Content) bool {
	ra, rb := a.DisplayRentPaise(), b.DisplayRentPaise()
	if (ra == nil) != (rb == nil) || (ra != nil && *ra != *rb) {
		return true
	}
	da, dbp := a.DisplayDepositPaise(), b.DisplayDepositPaise()
	if (da == nil) != (dbp == nil) || (da != nil && *da != *dbp) {
		return true
	}
	if len(a.Photos) != len(b.Photos) || !slices.Equal(a.Amenities, b.Amenities) {
		return true
	}
	fa, fb := a.Furnishing, b.Furnishing
	if (fa == nil) != (fb == nil) || (fa != nil && *fa != *fb) {
		return true
	}
	ta, tb := a.Terms.AvailableFrom, b.Terms.AvailableFrom
	return (ta == nil) != (tb == nil) || (ta != nil && !ta.Equal(*tb))
}

// checkPhotos keeps only photos uploaded to this listing, in the publisher's
// order (a photo cannot be borrowed from another listing).
func (s *Service) checkPhotos(ctx context.Context, tx pgx.Tx, listingID string, c *domain.Content) error {
	if len(c.Photos) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id::text, label FROM media.photos WHERE listing_id = $1 AND state <> 'rejected'`, listingID)
	if err != nil {
		return err
	}
	known := map[string]string{}
	for rows.Next() {
		var id, label string
		if err := rows.Scan(&id, &label); err != nil {
			rows.Close()
			return err
		}
		known[id] = label
	}
	rows.Close()
	kept := c.Photos[:0]
	for _, ph := range c.Photos {
		if _, ok := known[ph.ID]; ok {
			kept = append(kept, ph)
		}
	}
	c.Photos = kept
	return rows.Err()
}

// Delete removes a listing for the publisher (any status, BR-22).
func (s *Service) Delete(ctx context.Context, p auth.Principal, id string) error {
	ch := &search.Changes{}
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		l, err := s.owned(ctx, tx, id, p.UserID)
		if err != nil {
			return err
		}
		return s.Transition(ctx, tx, ch, l, domain.Deleted, "publisher", "")
	})
	if err == nil {
		ch.Publish(ctx, s.d.KV)
	}
	return err
}

// Act runs a publisher action: confirm availability, pause, resume, mark
// rented, relist (section 5.9).
func (s *Service) Act(ctx context.Context, p auth.Principal, id, action string) (*View, error) {
	var out *View
	ch := &search.Changes{}
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		l, err := s.owned(ctx, tx, id, p.UserID)
		if err != nil {
			return err
		}
		now := s.d.Now()
		switch action {
		case "confirmAvailable":
			switch l.Status {
			case domain.Live:
				// Already live: record the confirmation only.
				if _, err := tx.Exec(ctx, `UPDATE listing.listings SET last_confirmed_at = $2, reminder_sent_at = NULL WHERE id = $1`, l.ID, now); err != nil {
					return err
				}
				l.LastConfirmedAt, l.ReminderSentAt = &now, nil
				// The confirmation raises Best Match freshness at once.
				if err := s.Sync(ctx, tx, ch, l); err != nil {
					return err
				}
			case domain.LiveNotConfirmed, domain.PausedNotConfirmed:
				if err := s.Transition(ctx, tx, ch, l, domain.Live, "publisher", ""); err != nil {
					return err
				}
			default:
				return apperr.Msg(apperr.Conflict, "Only a live listing can be confirmed.")
			}
		case "pause":
			if err := s.Transition(ctx, tx, ch, l, domain.PausedByPublisher, "publisher", ""); err != nil {
				return err
			}
		case "resume":
			if l.Status != domain.PausedByPublisher {
				return apperr.Msg(apperr.Conflict, "Only a paused listing can be resumed.")
			}
			if err := s.Transition(ctx, tx, ch, l, domain.Live, "publisher", ""); err != nil {
				return err
			}
		case "markRented":
			if err := s.Transition(ctx, tx, ch, l, domain.Rented, "publisher", ""); err != nil {
				return err
			}
		case "relist":
			if l.Status != domain.Rented {
				return apperr.Msg(apperr.Conflict, "Only a rented listing can be relisted.")
			}
			if err := s.Transition(ctx, tx, ch, l, domain.Live, "publisher", ""); err != nil {
				return err
			}
		default:
			return apperr.Field("action", "Unknown action.")
		}
		if (action == "resume" || action == "relist") && l.Status == domain.Live {
			if ok, err := s.ent.Active(ctx, tx, p.UserID, "publisher"); err != nil {
				return err
			} else if !ok {
				return apperr.New(apperr.PlanRequired)
			}
		}
		out, err = s.view(ctx, tx, l)
		return err
	})
	if err == nil {
		ch.Publish(ctx, s.d.KV)
	}
	return out, err
}

// SetBeds updates free beds on a PG / hostel room option. With no free bed
// anywhere the listing shows as Full; a bed freeing up makes it Live again.
func (s *Service) SetBeds(ctx context.Context, p auth.Principal, id, optionID string, beds int) (*View, error) {
	if beds < 0 || beds > 10_000 {
		return nil, apperr.Field("availableBeds", "Beds must be 0 or more.")
	}
	var out *View
	ch := &search.Changes{}
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		l, err := s.owned(ctx, tx, id, p.UserID)
		if err != nil {
			return err
		}
		// The bed count is part of the listing: no change while the listing
		// cannot be edited (suspended, paused for its plan, rejected).
		if !domain.CanEdit(l.Status) {
			return apperr.Msg(apperr.Conflict, "This listing cannot be edited now.")
		}
		o := l.Content.RoomOption(optionID)
		if o == nil {
			return apperr.New(apperr.NotFound)
		}
		o.AvailableBeds = beds
		body, err := json.Marshal(l.Content)
		if err != nil {
			return err
		}
		now := s.d.Now()
		if _, err := tx.Exec(ctx, `UPDATE listing.listings SET content = $2, updated_at = $3 WHERE id = $1`, l.ID, body, now); err != nil {
			return err
		}
		free := false
		for _, ro := range l.Content.RoomOptions {
			free = free || ro.AvailableBeds > 0
		}
		switch {
		case !free && domain.Allowed(l.Status, domain.Full):
			err = s.Transition(ctx, tx, ch, l, domain.Full, "publisher", "")
		case free && l.Status == domain.Full:
			err = s.Transition(ctx, tx, ch, l, domain.Live, "publisher", "")
		case domain.InSearch(l.Status):
			err = s.Sync(ctx, tx, ch, l)
		}
		if err != nil {
			return err
		}
		out, err = s.view(ctx, tx, l)
		return err
	})
	if err == nil {
		ch.Publish(ctx, s.d.KV)
	}
	return out, err
}

// Declaration and submit

// Declaration is the current text for the publisher's role.
type Declaration struct {
	Role         string   `json:"role"`
	Version      int      `json:"version"`
	Common       []string `json:"common"`
	RoleSpecific string   `json:"roleSpecific"`
}

// CurrentDeclaration returns the newest declaration text for a role.
func (s *Service) CurrentDeclaration(ctx context.Context, q db.Querier, role string) (*Declaration, error) {
	d := &Declaration{Role: role}
	err := q.QueryRow(ctx, `SELECT version, common, role_specific FROM declaration.texts WHERE role = $1
		ORDER BY version DESC LIMIT 1`, role).Scan(&d.Version, &d.Common, &d.RoleSpecific)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.NotFound)
	}
	return d, err
}

// Signature is the signed declaration from the app.
type Signature struct {
	DeclarationVersion int    `json:"declarationVersion"`
	TypedName          string `json:"typedName"`
	SignaturePNG       Bytes  `json:"signaturePng"`
	Agreed             bool   `json:"agreed"`
}

// Bytes reads either a JSON array of byte values (what the app sends) or a
// base64 string.
type Bytes []byte

func (b *Bytes) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		var s []byte
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*b = s
		return nil
	}
	var ints []int
	if err := json.Unmarshal(data, &ints); err != nil {
		return err
	}
	out := make([]byte, len(ints))
	for i, v := range ints {
		if v < 0 || v > 255 {
			return errors.New("byte out of range")
		}
		out[i] = byte(v)
	}
	*b = out
	return nil
}

const maxSignatureBytes = 300 << 10

// Submit signs the declaration and sends the listing for review (section
// 6.2): verified email and WhatsApp number, a publisher plan (active or
// waiting), the complete required set, the current declaration version, the
// typed name matching the account name, a drawn signature and agreement.
func (s *Service) Submit(ctx context.Context, p auth.Principal, id string, sig Signature) (*View, error) {
	if err := s.canPublish(ctx, p, ""); err != nil {
		return nil, err
	}
	// The stored signature is the server's own encoding of the drawing.
	clean, err := checkSignature(sig)
	if err != nil {
		return nil, err
	}
	sig.SignaturePNG = clean
	signer, err := s.signer(ctx, p, sig)
	if err != nil {
		return nil, err
	}
	signatureKey := fmt.Sprintf("signatures/%s/%s.png", id, ids.New())
	if ids.Valid(id) {
		if err := s.d.Objects.Put(ctx, s.d.Cfg.R2PrivateBucket, signatureKey, "image/png", sig.SignaturePNG); err != nil {
			return nil, err
		}
	}
	var out *View
	ch := &search.Changes{}
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		l, err := s.owned(ctx, tx, id, p.UserID)
		if err != nil {
			return err
		}
		content := l.Content
		if l.PendingContent != nil {
			content = *l.PendingContent
		}
		if err := s.submittable(ctx, tx, l, &content, p.Role); err != nil {
			return err
		}
		typed := s.settleNearby(&content)
		now := s.d.Now()
		if err := s.recordSignature(ctx, tx, l, p, sig, signer, signatureKey, now); err != nil {
			return err
		}
		if err := s.applySubmitted(ctx, tx, l, content, now); err != nil {
			return err
		}
		if err := s.queueTypedPlaces(ctx, tx, l, &content, typed); err != nil {
			return err
		}
		if err := s.Transition(ctx, tx, ch, l, domain.PendingReview, "publisher", ""); err != nil {
			return err
		}
		if s.Reviewer != nil {
			if err := s.Reviewer.Enqueue(ctx, tx, l); err != nil {
				return err
			}
		}
		out, err = s.view(ctx, tx, l)
		return err
	})
	if err != nil {
		// The signature object is orphaned if the record was not stored.
		_ = s.d.Objects.Delete(context.WithoutCancel(ctx), s.d.Cfg.R2PrivateBucket, signatureKey)
		return nil, err
	}
	ch.Publish(ctx, s.d.KV)
	return out, nil
}

// maxSignaturePixels bounds the memory one signature takes to decode (4
// bytes a pixel, 8 for a 16-bit image). A phone or tablet signature pad at
// three device pixels a point is well under a million pixels.
const maxSignaturePixels = 4 << 20

// checkSignature: agreement ticked and a drawn signature of a sane size. It
// returns the signature encoded again by the server. The drawing is decoded
// in full first: a file whose header promises a small image but whose data
// expands to gigabytes (a decompression bomb) is refused here, and what is
// stored and later placed in the staff's signed-declaration PDF is never the
// caller's own bytes.
func checkSignature(sig Signature) ([]byte, error) {
	if !sig.Agreed {
		return nil, apperr.Field("agreed", "Please tick 'I agree to this declaration'.")
	}
	if len(sig.SignaturePNG) == 0 || len(sig.SignaturePNG) > maxSignatureBytes {
		return nil, apperr.Field("signaturePng", "Please draw your signature.")
	}
	again := apperr.Field("signaturePng", "Please draw your signature again.")
	cfg, err := png.DecodeConfig(bytes.NewReader(sig.SignaturePNG))
	if err != nil || cfg.Width < 50 || cfg.Height < 20 || cfg.Width > 4096 || cfg.Height > 4096 ||
		cfg.Width*cfg.Height > maxSignaturePixels {
		return nil, again
	}
	img, err := png.Decode(bytes.NewReader(sig.SignaturePNG))
	if err != nil {
		return nil, again
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil || out.Len() > 4*maxSignatureBytes {
		return nil, again
	}
	return out.Bytes(), nil
}

// signerInfo is what the signed record states about the signer.
type signerInfo struct {
	user   *identity.User
	number string
	decl   *Declaration
}

// signer checks the signer: the typed name matches the account, the number
// is verified, a publisher plan exists and the declaration is current.
func (s *Service) signer(ctx context.Context, p auth.Principal, sig Signature) (signerInfo, error) {
	user, err := s.ids.Load(ctx, s.d.Pool, p.UserID)
	if err != nil {
		return signerInfo{}, err
	}
	if !text.NameMatches(sig.TypedName, user.FullName) {
		return signerInfo{}, apperr.New(apperr.NameMismatch)
	}
	number, err := s.ids.VerifiedNumber(ctx, s.d.Pool, p.UserID)
	if err != nil {
		return signerInfo{}, err
	}
	if number == "" {
		return signerInfo{}, apperr.New(apperr.NumberNotVerified)
	}
	if ok, err := s.ent.PublisherCanSubmit(ctx, s.d.Pool, p.UserID); err != nil {
		return signerInfo{}, err
	} else if !ok {
		return signerInfo{}, apperr.New(apperr.PlanRequired)
	}
	decl, err := s.CurrentDeclaration(ctx, s.d.Pool, p.Role)
	if err != nil {
		return signerInfo{}, err
	}
	if sig.DeclarationVersion != decl.Version {
		return signerInfo{}, apperr.Msg(apperr.Conflict, "The declaration was updated. Please read it again and sign.")
	}
	return signerInfo{user: user, number: number, decl: decl}, nil
}

// submittable: the required set is complete and the status allows a
// submission (a Live listing only with changes waiting to be signed).
func (s *Service) submittable(ctx context.Context, tx pgx.Tx, l *Listing, content *domain.Content, role string) error {
	if issues := s.submitIssues(ctx, tx, l.ID, content, role); len(issues) > 0 {
		fields := map[string]string{}
		for _, i := range issues {
			fields[string(i)] = "required"
		}
		return apperr.Fields(fields)
	}
	switch {
	case l.Status == domain.Draft || l.Status == domain.ChangesRequested:
		return nil
	case domain.InSearch(l.Status) || l.Status == domain.PausedNotConfirmed:
		if l.PendingContent == nil {
			return apperr.Msg(apperr.Conflict, "There are no changes to sign.")
		}
		return nil
	default:
		return apperr.Msg(apperr.Conflict, "This listing cannot be submitted now.")
	}
}

// recordSignature stores the immutable signed record with the SHA-256 of
// its canonical form (DECL-02).
func (s *Service) recordSignature(ctx context.Context, tx pgx.Tx, l *Listing, p auth.Principal, sig Signature, who signerInfo,
	signatureKey string, now time.Time) error {
	client := httpx.ClientOf(ctx)
	typed := text.CollapseSpaces(sig.TypedName)
	record := map[string]any{
		"listingId": l.ID, "publisherId": p.UserID, "role": p.Role, "version": who.decl.Version,
		"typedName": typed, "email": who.user.Email, "phone": who.number,
		"ip": client.IP, "device": client.Device, "appVersion": client.Version, "signedAt": now.UTC().Format(time.RFC3339Nano),
		"signatureSha256": hashHex(sig.SignaturePNG), "declaration": who.decl,
	}
	canonical, err := json.Marshal(record)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO declaration.signatures (id, listing_id, publisher_id, role, version, typed_name,
			signature_key, email, phone_masked, ip, device, signed_at, sha256)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		ids.New(), l.ID, p.UserID, p.Role, who.decl.Version, typed, signatureKey, who.user.Email,
		maskNumber(who.number), client.IP, strings.TrimSpace(client.Device+" "+client.Version), now, hashHex(canonical))
	return err
}

// applySubmitted makes the signed content the listing's content.
func (s *Service) applySubmitted(ctx context.Context, tx pgx.Tx, l *Listing, content domain.Content, now time.Time) error {
	body, err := json.Marshal(content)
	if err != nil {
		return err
	}
	l.Content, l.PendingContent = content, nil
	l.StrengthPct = domain.Strength(&content)
	if _, err := tx.Exec(ctx, `UPDATE listing.listings SET content = $2, pending_content = NULL, category = $3, name = $4,
			pincode = $5, strength_pct = $6, submitted_at = $7, updated_at = $7, meaningful_update_at = $7, version = version + 1
		WHERE id = $1`, l.ID, body, content.Category, content.Name, content.Address.Pincode, l.StrengthPct, now); err != nil {
		return err
	}
	l.MeaningfulAt = now
	return nil
}

// submitIssues validates the required set, counting only photos that were
// actually uploaded.
func (s *Service) submitIssues(ctx context.Context, tx pgx.Tx, listingID string, c *domain.Content, role string) []domain.Issue {
	var uploaded int
	_ = tx.QueryRow(ctx, `SELECT count(*) FROM media.photos WHERE listing_id = $1 AND state IN ('processing', 'ready')
		AND id::text = ANY ($2)`, listingID, photoIDs(c)).Scan(&uploaded)
	issues := domain.Validate(c, role, s.d.Now(), s.d.S().Int(settings.MaxPhotos))
	if uploaded < len(c.Photos) && !slices.Contains(issues, domain.Issue("photoMissing")) {
		issues = append(issues, "photoMissing")
	}
	return issues
}

func photoIDs(c *domain.Content) []string {
	out := make([]string, 0, len(c.Photos))
	for _, p := range c.Photos {
		out = append(out, p.ID)
	}
	return out
}

func hashHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func maskNumber(n string) string {
	if len(n) < 4 {
		return "****"
	}
	return strings.Repeat("*", len(n)-4) + n[len(n)-4:]
}
