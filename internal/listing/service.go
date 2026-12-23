// Package listing is the publisher side of listings (LIST, MEDIA, DECL):
// drafts, the 14-section form, photos, the signed declaration, the life
// cycle of section 5.7 and the transitions of section 5.9. It keeps the
// search read model in step with every status change.
package listing

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"bricksmela/backend/internal/billing"
	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/identity"
	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/search"
)

// Reviewer receives submitted listings: automatic checks and the moderation
// queue (implemented by the moderation module).
type Reviewer interface {
	Enqueue(ctx context.Context, tx pgx.Tx, l *Listing) error
	Dequeue(ctx context.Context, tx pgx.Tx, listingID string) error
	// Recheck runs the automatic checks again for a listing waiting in
	// review (a photo safety result arrived); its place in the queue stays.
	Recheck(ctx context.Context, tx pgx.Tx, l *Listing) error
	// TextFlags are the automatic flags raised by the words of a listing.
	TextFlags(ctx context.Context, q db.Querier, c *domain.Content) ([]string, error)
}

// Service is the listing module: drafts, the form, photos, the declaration
// and the life cycle of a listing.
type Service struct {
	d        *core.Deps
	ids      *identity.Service
	ent      *billing.Entitlements
	loc      *catalog.Locations
	Reviewer Reviewer
}

// New builds the listing module and registers what it does when an account
// is closed.
func New(d *core.Deps, ident *identity.Service, ent *billing.Entitlements, loc *catalog.Locations) *Service {
	s := &Service{d: d, ids: ident, ent: ent, loc: loc}
	ident.OnClose(s.closeAccount)
	return s
}

// Listing is one listing row.
type Listing struct {
	ID              string
	PublisherID     string
	PublisherRole   string
	Status          string
	PreviousStatus  *string
	StatusNote      *string
	Content         domain.Content
	PendingContent  *domain.Content
	CityID          *string
	LocalityID      *string
	Lat, Lng        *float64
	LocationExact   bool
	StrengthPct     int
	RatingAvg       float64
	RatingCount     int
	CreatedAt       time.Time
	UpdatedAt       time.Time
	MeaningfulAt    time.Time
	PublishedAt     *time.Time
	LastConfirmedAt *time.Time
	ReminderSentAt  *time.Time
	DuplicateGroup  *string
	PublicCoverKey  *string
	City            string
}

const selectListing = `SELECT id, publisher_id, publisher_role, status, previous_status, status_note, content, pending_content,
	city_id::text, locality_id::text, ST_Y(location::geometry), ST_X(location::geometry), location_exact, strength_pct,
	rating_avg::float8, rating_count, created_at, updated_at, meaningful_update_at, published_at, last_confirmed_at,
	reminder_sent_at, duplicate_group::text, public_cover_key, city
	FROM listing.listings`

func scanListing(row pgx.Row) (*Listing, error) {
	l := &Listing{}
	var content, pending []byte
	err := row.Scan(&l.ID, &l.PublisherID, &l.PublisherRole, &l.Status, &l.PreviousStatus, &l.StatusNote, &content, &pending,
		&l.CityID, &l.LocalityID, &l.Lat, &l.Lng, &l.LocationExact, &l.StrengthPct, &l.RatingAvg, &l.RatingCount,
		&l.CreatedAt, &l.UpdatedAt, &l.MeaningfulAt, &l.PublishedAt, &l.LastConfirmedAt, &l.ReminderSentAt,
		&l.DuplicateGroup, &l.PublicCoverKey, &l.City)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(content, &l.Content); err != nil {
		return nil, err
	}
	if pending != nil {
		var p domain.Content
		if err := json.Unmarshal(pending, &p); err != nil {
			return nil, err
		}
		l.PendingContent = &p
	}
	return l, nil
}

// Get loads a listing (any status except hard-gone).
func (s *Service) Get(ctx context.Context, q db.Querier, id string) (*Listing, error) {
	if !ids.Valid(id) {
		return nil, apperr.New(apperr.NotFound)
	}
	l, err := scanListing(q.QueryRow(ctx, selectListing+` WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.NotFound)
	}
	return l, err
}

// GetForUpdate loads and locks a listing inside tx.
func (s *Service) GetForUpdate(ctx context.Context, tx pgx.Tx, id string) (*Listing, error) {
	if !ids.Valid(id) {
		return nil, apperr.New(apperr.NotFound)
	}
	l, err := scanListing(tx.QueryRow(ctx, selectListing+` WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.NotFound)
	}
	return l, err
}

// owned loads and locks a listing that belongs to publisherID; anything else
// is NOT_FOUND (no hint that it exists, SEC-06).
func (s *Service) owned(ctx context.Context, tx pgx.Tx, id, publisherID string) (*Listing, error) {
	l, err := s.GetForUpdate(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if l.PublisherID != publisherID || l.Status == domain.Deleted {
		return nil, apperr.New(apperr.NotFound)
	}
	return l, nil
}

// Transitions

// Transition changes a listing's status if section 5.9 allows it, records
// the history, keeps search in step, starts a waiting publisher plan on the
// first live listing, and tells the publisher.
func (s *Service) Transition(ctx context.Context, tx pgx.Tx, ch *search.Changes, l *Listing, to, actor, note string) error {
	if !domain.Allowed(l.Status, to) {
		return apperr.Msg(apperr.Conflict, "This change is not possible for the listing's current status.")
	}
	now := s.d.Now()
	from := l.Status
	var statusNote *string
	if note != "" {
		statusNote = &note
	}
	l.PreviousStatus, l.Status, l.StatusNote = &from, to, statusNote
	firstLive := to == domain.Live && l.PublishedAt == nil
	if firstLive {
		l.PublishedAt = &now
	}
	// Going live starts the availability check afresh, from wherever the
	// listing comes: a listing relisted, resumed, restored by staff or
	// brought back by a renewed plan would otherwise carry a reminder from
	// before it left search and be paused again within the hour.
	if to == domain.Live && (from == domain.LiveNotConfirmed || !domain.InSearch(from)) {
		l.LastConfirmedAt, l.ReminderSentAt = &now, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE listing.listings SET status = $2, previous_status = $3, status_note = $4,
			published_at = $5, last_confirmed_at = $6, reminder_sent_at = $7, updated_at = $8,
			deleted_at = CASE WHEN $2 = 'deleted' THEN $8 ELSE deleted_at END
		WHERE id = $1`, l.ID, to, from, statusNote, l.PublishedAt, l.LastConfirmedAt, l.ReminderSentAt, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO listing.history (listing_id, from_status, to_status, actor, note, at) VALUES ($1, $2, $3, $4, $5, $6)`,
		l.ID, from, to, actor, note, now); err != nil {
		return err
	}
	if to == domain.Live && l.PublisherRole != "" {
		if err := s.ent.StartWaitingPublisher(ctx, tx, l.PublisherID); err != nil {
			return err
		}
	}
	if err := s.Sync(ctx, tx, ch, l); err != nil {
		return err
	}
	if to == domain.Deleted {
		if err := s.deleteChildren(ctx, tx, l.ID); err != nil {
			return err
		}
	}
	if s.Reviewer != nil && from == domain.PendingReview && to != domain.PendingReview {
		if err := s.Reviewer.Dequeue(ctx, tx, l.ID); err != nil {
			return err
		}
	}
	if err := s.d.Jobs.InsertTx(ctx, tx, CoverSyncArgs{ListingID: l.ID}, nil); err != nil {
		return err
	}
	// A listing newly in search may match saved searches (ALERT-01).
	if domain.InSearch(to) && !domain.InSearch(from) {
		if err := s.d.Jobs.InsertTx(ctx, tx, search.AlertArgs{ListingID: l.ID}, &river.InsertOpts{ScheduledAt: now.Add(5 * time.Second)}); err != nil {
			return err
		}
	}
	if msg, ok := statusMessage(to, l.Content.Name, note); ok && actor != "publisher" {
		return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: l.PublisherID, Type: "listingStatus", Title: msg.title, Body: msg.body,
			Data: map[string]string{"listingId": l.ID, "status": to}})
	}
	return nil
}

// deleteChildren removes what belongs only to a deleted listing: reviews go
// with it (BR-23), leads are withdrawn, favourites removed.
func (s *Service) deleteChildren(ctx context.Context, tx pgx.Tx, id string) error {
	now := s.d.Now()
	for _, q := range []string{
		`DELETE FROM engagement.reviews WHERE listing_id = $1`,
		`DELETE FROM engagement.favourites WHERE listing_id = $1`,
		`DELETE FROM engagement.recently_viewed WHERE listing_id = $1`,
	} {
		if _, err := tx.Exec(ctx, q, id); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE engagement.leads SET withdrawn_at = $2, updated_at = $2 WHERE listing_id = $1 AND withdrawn_at IS NULL`, id, now)
	if err != nil {
		return err
	}
	// Photos are removed from storage by the cleanup job.
	return s.d.Jobs.InsertTx(ctx, tx, PhotoCleanupArgs{ListingID: id}, nil)
}

type message struct{ title, body string }

func statusMessage(to, name, note string) (message, bool) {
	switch to {
	case domain.Live:
		return message{"Your listing is live", name + " is now visible to tenants."}, true
	case domain.ChangesRequested:
		return message{"Changes requested", name + ": " + orDefault(note, "please review the moderator's message.")}, true
	case domain.Rejected:
		return message{"Listing not approved", name + ": " + orDefault(note, "it could not be approved.")}, true
	case domain.Suspended:
		return message{"Listing suspended", name + " is hidden while we review it."}, true
	case domain.PausedNotConfirmed:
		return message{"Listing paused", name + " was paused because availability was not confirmed. Confirm it to go live again."}, true
	case domain.PausedPlanExpired:
		return message{"Listing paused", name + " was paused because your plan ended. Renew to restore it."}, true
	case domain.LiveNotConfirmed:
		return message{"Please confirm availability", "Is " + name + " still available? Confirm it in one tap."}, true
	}
	return message{}, false
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// Sync puts a listing into search when it is Live, and takes it out
// otherwise. Locations are resolved from the PIN code and locality unless the
// publisher pinned exact GPS (BR-29).
func (s *Service) Sync(ctx context.Context, tx pgx.Tx, ch *search.Changes, l *Listing) error {
	if !domain.InSearch(l.Status) {
		return search.Remove(ctx, tx, ch, l.ID)
	}
	located, ok := s.loc.Dict().Resolve(l.Content.Address.Pincode, l.Content.Address.Locality)
	if g := l.Content.Address.GPS; g != nil {
		located.Lat, located.Lng, located.Exact = g.Lat, g.Lng, true
		ok = true
	}
	if !ok {
		// Without a location the listing cannot be found by place; it stays out
		// of search and moderators see the flag.
		return search.Remove(ctx, tx, ch, l.ID)
	}
	city := located.City
	if city == "" {
		city = l.Content.Address.City
	}
	if _, err := tx.Exec(ctx, `UPDATE listing.listings SET city_id = nullif($2, '')::uuid, locality_id = nullif($3, '')::uuid,
			location = ST_SetSRID(ST_MakePoint($4, $5), 4326)::geography, location_exact = $6, city = $7, state = $8
		WHERE id = $1`, l.ID, located.CityID, located.LocalityID, located.Lng, located.Lat, located.Exact, city, located.State); err != nil {
		return err
	}
	var blur *string
	if err := tx.QueryRow(ctx, `SELECT (SELECT blurhash FROM media.photos WHERE listing_id = $1 AND id::text = $2)`,
		l.ID, coverID(&l.Content)).Scan(&blur); err != nil {
		return err
	}
	row := search.Row{
		ListingID: l.ID, PublisherID: l.PublisherID, PublisherRole: l.PublisherRole, Content: &l.Content,
		CityID: located.CityID, City: city, StateID: catalog.StateID(located.State), LocalityID: located.LocalityID, Lat: located.Lat, Lng: located.Lng,
		LocationExact: located.Exact, RatingAvg: l.RatingAvg, RatingCount: l.RatingCount, StrengthPct: l.StrengthPct,
		PublishedAt: deref(l.PublishedAt, s.d.Now()), UpdatedAt: l.MeaningfulAt, ConfirmedAt: l.LastConfirmedAt,
		NotConfirmed: l.Status == domain.LiveNotConfirmed, DuplicateGroup: l.DuplicateGroup, PhotoCount: len(l.Content.Photos),
	}
	if l.PublicCoverKey != nil {
		row.CoverKey = *l.PublicCoverKey
	}
	if blur != nil {
		row.CoverBlurHash = *blur
	}
	var featured *time.Time
	if err := tx.QueryRow(ctx, `SELECT max(ends_at) FROM billing.boosts WHERE listing_id = $1 AND status = 'active' AND ends_at > $2`,
		l.ID, s.d.Now()).Scan(&featured); err != nil {
		return err
	}
	if s.d.S().Bool(settings.FeatureBoost) {
		row.FeaturedUntil = featured
	}
	return search.Project(ctx, tx, ch, row)
}

func coverID(c *domain.Content) string {
	if p := c.Cover(); p != nil {
		return p.ID
	}
	return ""
}

func deref(t *time.Time, d time.Time) time.Time {
	if t == nil {
		return d
	}
	return *t
}

// Account and plan effects

// closeAccount deletes every listing of a closed account (deleted or banned).
func (s *Service) closeAccount(ctx context.Context, tx pgx.Tx, userID, reason string) error {
	ch := &search.Changes{}
	rows, err := tx.Query(ctx, `SELECT id FROM listing.listings WHERE publisher_id = $1 AND status <> 'deleted'`, userID)
	if err != nil {
		return err
	}
	var list []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		list = append(list, id)
	}
	rows.Close()
	for _, id := range list {
		l, err := s.GetForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := s.Transition(ctx, tx, ch, l, domain.Deleted, "system", "account "+reason); err != nil {
			return err
		}
	}
	// After the commit: bumped before it, a search in the gap would cache
	// the old rows under the new version.
	db.AfterCommit(tx, func() { ch.Publish(ctx, s.d.KV) })
	return nil
}

// PublisherPlanEnded applies the end of a publisher plan (BR-15 / BR-16):
// with auto-renew (renewal failed or turned off) listings pause for N days;
// a one-time plan deletes them.
func (s *Service) PublisherPlanEnded(ctx context.Context, tx pgx.Tx, userID string, autoRenew bool) error {
	ch := &search.Changes{}
	rows, err := tx.Query(ctx, `SELECT id FROM listing.listings WHERE publisher_id = $1
		AND status NOT IN ('deleted', 'rejected', 'draft', 'pausedPlanExpired')`, userID)
	if err != nil {
		return err
	}
	var list []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		list = append(list, id)
	}
	rows.Close()
	now := s.d.Now()
	keep := s.d.S().Int(settings.PausedRetentionDays)
	for _, id := range list {
		l, err := s.GetForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		to := domain.Deleted
		if autoRenew {
			if l.Status == domain.Suspended {
				// It stays suspended, with everything it holds. Restore
				// sees the missing plan when the suspension is lifted.
				continue
			}
			to = domain.PausedPlanExpired
		}
		if !domain.Allowed(l.Status, to) {
			continue
		}
		if err := s.Transition(ctx, tx, ch, l, to, "system", "plan ended"); err != nil {
			return err
		}
		if to == domain.PausedPlanExpired {
			if _, err := tx.Exec(ctx, `UPDATE listing.listings SET paused_until = $2 WHERE id = $1`,
				id, ist.PlanEnd(now, keep)); err != nil {
				return err
			}
		}
	}
	// After the commit: bumped before it, a search in the gap would cache
	// the old rows under the new version.
	db.AfterCommit(tx, func() { ch.Publish(ctx, s.d.KV) })
	return nil
}

// PublisherPlanRestored returns listings paused for an expired plan to their
// previous status when the publisher renews in time (BR-15).
func (s *Service) PublisherPlanRestored(ctx context.Context, tx pgx.Tx, userID string) error {
	ch := &search.Changes{}
	rows, err := tx.Query(ctx, `SELECT id FROM listing.listings WHERE publisher_id = $1 AND status = 'pausedPlanExpired'`, userID)
	if err != nil {
		return err
	}
	var list []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		list = append(list, id)
	}
	rows.Close()
	for _, id := range list {
		l, err := s.GetForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := s.Restore(ctx, tx, ch, l, "system", "plan renewed", "plan renewed"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE listing.listings SET paused_until = NULL WHERE id = $1`, id); err != nil {
			return err
		}
	}
	// After the commit: bumped before it, a search in the gap would cache
	// the old rows under the new version.
	db.AfterCommit(tx, func() { ch.Publish(ctx, s.d.KV) })
	return nil
}

// Restore puts a listing that was hidden (suspended, or paused for an expired
// plan) back to the status it had before it was hidden, with history
// (section 5.9):
//
//   - One that was in search goes Live again.
//   - One that was waiting for review goes back to the queue.
//   - Any other status is put back as it was. A listing that was never
//     approved, was rented, or was paused by its publisher does not become
//     Live because something else about it was undone.
//   - Without a publisher plan (it ended while the listing was suspended)
//     the listing waits as "paused, plan expired" for the usual number of
//     days, and renewing returns it to that same earlier status.
//
// liveNote is the status note of a listing that goes Live; historyNote says
// why, in the listing's history.
func (s *Service) Restore(ctx context.Context, tx pgx.Tx, ch *search.Changes, l *Listing, actor, liveNote, historyNote string) error {
	from := l.Status
	// The status before it was hidden. A listing can be hidden twice over
	// (paused for its plan, then suspended), so the history is read back to
	// the last change that came from a status that is not a hidden one.
	var before *string
	err := tx.QueryRow(ctx, `SELECT from_status FROM listing.history
		WHERE listing_id = $1 AND to_status IN ('suspended', 'pausedPlanExpired')
			AND from_status NOT IN ('suspended', 'pausedPlanExpired')
		ORDER BY id DESC LIMIT 1`, l.ID).Scan(&before)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	was := domain.Live
	if before != nil && *before != "" {
		was = *before
	}
	planned, err := s.ent.PublisherCanSubmit(ctx, tx, l.PublisherID)
	if err != nil {
		return err
	}
	if planned && domain.InSearch(was) {
		// A listing that is live again has no pause counting down.
		if _, err := tx.Exec(ctx, `UPDATE listing.listings SET paused_until = NULL WHERE id = $1`, l.ID); err != nil {
			return err
		}
		return s.Transition(ctx, tx, ch, l, domain.Live, actor, liveNote)
	}
	now := s.d.Now()
	to, previous := was, from
	var pausedUntil *time.Time
	if !planned {
		to, previous = domain.PausedPlanExpired, was
		until := ist.PlanEnd(now, s.d.S().Int(settings.PausedRetentionDays))
		pausedUntil = &until
	}
	if to == from {
		return nil
	}
	// A pause that is still counting down keeps its date; one put back to
	// another status has none.
	if _, err := tx.Exec(ctx, `UPDATE listing.listings SET status = $2, previous_status = $3, status_note = NULL,
			paused_until = CASE WHEN $4::timestamptz IS NULL THEN NULL WHEN paused_until > $5 THEN paused_until ELSE $4 END,
			updated_at = $5
		WHERE id = $1`, l.ID, to, previous, pausedUntil, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO listing.history (listing_id, from_status, to_status, actor, note, at) VALUES ($1, $2, $3, $4, $5, $6)`,
		l.ID, from, to, actor, historyNote, now); err != nil {
		return err
	}
	l.PreviousStatus, l.Status, l.StatusNote = &previous, to, nil
	if to == domain.PendingReview && s.Reviewer != nil {
		return s.Reviewer.Enqueue(ctx, tx, l)
	}
	return nil
}

// accountSuspendedNote marks listings hidden because their publisher's
// account is suspended, so reinstating restores exactly those.
const accountSuspendedNote = "account suspended"

// SuspendPublisher hides a suspended publisher's listings (section 3.5).
func (s *Service) SuspendPublisher(ctx context.Context, tx pgx.Tx, userID string) error {
	ch := &search.Changes{}
	rows, err := tx.Query(ctx, `SELECT id FROM listing.listings WHERE publisher_id = $1
		AND status NOT IN ('draft', 'deleted', 'rejected', 'suspended')`, userID)
	if err != nil {
		return err
	}
	list, err := db.Strings(rows)
	if err != nil {
		return err
	}
	for _, id := range list {
		l, err := s.GetForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := s.Transition(ctx, tx, ch, l, domain.Suspended, "system", accountSuspendedNote); err != nil {
			return err
		}
	}
	// After the commit: bumped before it, a search in the gap would cache
	// the old rows under the new version.
	db.AfterCommit(tx, func() { ch.Publish(ctx, s.d.KV) })
	return nil
}

// RestoreReported returns a listing hidden by user reports once staff find
// no breach. If the publisher's account has been suspended meanwhile, the
// listing stays hidden with the account and returns when the account does:
// it is not put back in search for the time of the suspension.
func (s *Service) RestoreReported(ctx context.Context, tx pgx.Tx, ch *search.Changes, l *Listing, actor, historyNote string) error {
	var suspended bool
	if err := tx.QueryRow(ctx, `SELECT status = 'suspended' FROM identity.users WHERE id = $1`, l.PublisherID).Scan(&suspended); err != nil {
		return err
	}
	if !suspended {
		return s.Restore(ctx, tx, ch, l, actor, "", historyNote)
	}
	now := s.d.Now()
	note := accountSuspendedNote
	if _, err := tx.Exec(ctx, `UPDATE listing.listings SET status_note = $2, updated_at = $3 WHERE id = $1`, l.ID, note, now); err != nil {
		return err
	}
	l.StatusNote = &note
	_, err := tx.Exec(ctx, `INSERT INTO listing.history (listing_id, from_status, to_status, actor, note, at) VALUES ($1, $2, $2, $3, $4, $5)`,
		l.ID, l.Status, actor, historyNote+": hidden with the suspended account", now)
	return err
}

// RestorePublisher returns listings hidden by an account suspension to
// their previous status when the suspension ends.
func (s *Service) RestorePublisher(ctx context.Context, tx pgx.Tx, userID string) error {
	ch := &search.Changes{}
	rows, err := tx.Query(ctx, `SELECT id FROM listing.listings WHERE publisher_id = $1 AND status = 'suspended' AND status_note = $2`,
		userID, accountSuspendedNote)
	if err != nil {
		return err
	}
	list, err := db.Strings(rows)
	if err != nil {
		return err
	}
	for _, id := range list {
		l, err := s.GetForUpdate(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := s.Restore(ctx, tx, ch, l, "system", "", "account reinstated"); err != nil {
			return err
		}
	}
	// After the commit: bumped before it, a search in the gap would cache
	// the old rows under the new version.
	db.AfterCommit(tx, func() { ch.Publish(ctx, s.d.KV) })
	return nil
}

// HasLive reports whether a publisher has a listing that has gone live (for
// starting a publisher plan at once, BR-07).
func (s *Service) HasLive(ctx context.Context, tx pgx.Tx, userID string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listing.listings WHERE publisher_id = $1 AND status IN ('live', 'liveNotConfirmed'))`, userID).Scan(&ok)
	return ok, err
}
