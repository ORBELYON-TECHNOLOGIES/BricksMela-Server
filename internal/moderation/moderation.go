// Package moderation runs the automatic checks on submitted listings
// (section 6.5), the go-live modes (section 6.4), the moderation queue and
// staff decisions (section 6.6, MOD).
package moderation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/geo"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/search"
)

// Service is the moderation module: the automatic checks, the queue and the
// staff decisions.
type Service struct {
	d        *core.Deps
	listings *listing.Service
	loc      *catalog.Locations
	// RefundCheck decides whether a rejection makes the publisher's plan
	// refundable (BR-17), set by the billing module.
	RefundCheck func(ctx context.Context, tx pgx.Tx, publisherID string) error
}

// New builds the moderation module and makes it the reviewer of submitted
// listings.
func New(d *core.Deps, listings *listing.Service, loc *catalog.Locations) *Service {
	s := &Service{d: d, listings: listings, loc: loc}
	listings.Reviewer = s
	return s
}

// AutoLiveArgs makes a clean listing live when its wait ends.
type AutoLiveArgs struct {
	ListingID string `json:"listingId"`
}

func (AutoLiveArgs) Kind() string { return "moderation.autoLive" }
func (AutoLiveArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 10}
}

// Enqueue runs the automatic checks and places the listing in the queue.
// With the auto-live mode and nothing flagged, it goes live after the wait
// unless a moderator acts first.
func (s *Service) Enqueue(ctx context.Context, tx pgx.Tx, l *listing.Listing) error {
	flags, err := s.Checks(ctx, tx, l)
	if err != nil {
		return err
	}
	now := s.d.Now()
	st := s.d.S()
	var autoAt *time.Time
	auto, err := s.autoLiveAllowed(ctx, tx, l.PublisherID)
	if err != nil {
		return err
	}
	held, err := s.documentsRequested(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	if auto && len(flags) == 0 && !held {
		t := now.Add(time.Duration(st.Int(settings.AutoLiveMinutes)) * time.Minute)
		autoAt = &t
	}
	if _, err := tx.Exec(ctx, `INSERT INTO moderation.queue (listing_id, submitted_at, flags, auto_live_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (listing_id) DO UPDATE SET submitted_at = excluded.submitted_at, flags = excluded.flags,
			auto_live_at = excluded.auto_live_at, claimed_by = NULL, claimed_at = NULL`, l.ID, now, flags, autoAt); err != nil {
		return err
	}
	if autoAt != nil {
		// An earlier auto-live job finds the new time in the queue and waits.
		return s.d.Jobs.InsertTx(ctx, tx, AutoLiveArgs{ListingID: l.ID}, &river.InsertOpts{ScheduledAt: *autoAt})
	}
	return nil
}

// documentsRequested reports that a moderator asked the publisher for
// documents and no decision has been made since. Such a listing waits for a
// moderator: it never goes live by itself, whatever the publisher changes
// or uploads in the meantime.
func (s *Service) documentsRequested(ctx context.Context, tx pgx.Tx, listingID string) (bool, error) {
	var last string
	err := tx.QueryRow(ctx, `SELECT decision FROM moderation.decisions WHERE listing_id = $1 ORDER BY at DESC LIMIT 1`, listingID).Scan(&last)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return last == "askDocuments", err
}

// autoLiveAllowed applies the go-live mode (section 6.4): auto-live for
// everyone, for e-KYC verified publishers only, or never (manual approval).
func (s *Service) autoLiveAllowed(ctx context.Context, q db.Querier, publisherID string) (bool, error) {
	switch s.d.S().String(settings.GoLiveMode) {
	case "autoLive":
		return true, nil
	case "ekyc":
		var ok bool
		err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM identity.kyc WHERE user_id = $1 AND status = 'verified')`, publisherID).Scan(&ok)
		return ok, err
	default:
		return false, nil
	}
}

// Recheck refreshes a waiting listing's flags and auto-live time without
// moving it in the queue. A listing a moderator has claimed keeps waiting
// for that moderator.
func (s *Service) Recheck(ctx context.Context, tx pgx.Tx, l *listing.Listing) error {
	flags, err := s.Checks(ctx, tx, l)
	if err != nil {
		return err
	}
	auto, err := s.autoLiveAllowed(ctx, tx, l.PublisherID)
	if err != nil {
		return err
	}
	held, err := s.documentsRequested(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	// The auto-live wait still counts from submission (never before now).
	var at *time.Time
	err = tx.QueryRow(ctx, `UPDATE moderation.queue SET flags = $2,
			auto_live_at = CASE WHEN $3 THEN greatest(submitted_at + make_interval(mins => $4), $5::timestamptz) END
		WHERE listing_id = $1 AND claimed_by IS NULL RETURNING auto_live_at`,
		l.ID, flags, auto && len(flags) == 0 && !held, s.d.S().Int(settings.AutoLiveMinutes), s.d.Now()).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil || at == nil {
		return err
	}
	return s.d.Jobs.InsertTx(ctx, tx, AutoLiveArgs{ListingID: l.ID}, &river.InsertOpts{ScheduledAt: *at})
}

// Dequeue removes a listing from the queue (decided, deleted or withdrawn).
func (s *Service) Dequeue(ctx context.Context, tx pgx.Tx, listingID string) error {
	_, err := tx.Exec(ctx, `DELETE FROM moderation.queue WHERE listing_id = $1`, listingID)
	return err
}

// TextFlags are the automatic flags that the listing's words alone raise: a
// blocked phrase, or contact details typed into a short field. A publisher's
// edit to a published listing is held to them too (listing.Service.Save).
func (s *Service) TextFlags(ctx context.Context, q db.Querier, c *domain.Content) ([]string, error) {
	flags := []string{}
	blocked, err := words(ctx, q, "blocked")
	if err != nil {
		return nil, err
	}
	all := strings.Join(append([]string{c.Name, c.Keyword, c.Description, c.Address.FullAddress, c.Rules.OtherRules,
		c.Rent.DepositTerms, c.Address.Directions}, c.Aliases...), " \n ")
	if phrase, ok := text.ContainsPhrase(all, blocked); ok {
		flags = append(flags, "blockedPhrase:"+phrase)
	}
	// Free-text fields are scrubbed automatically; short fields are not, so a
	// number typed into the name, keyword, address or aliases is flagged.
	short := strings.Join(append([]string{c.Name, c.Keyword, c.Address.FullAddress, c.Address.Landmark, c.Address.Street}, c.Aliases...), " \n ")
	if text.HasContact(short) {
		flags = append(flags, "contactInText")
	}
	return flags, nil
}

// Checks returns the automatic flags for a listing (section 6.5).
func (s *Service) Checks(ctx context.Context, q db.Querier, l *listing.Listing) ([]string, error) {
	c := &l.Content
	flags, err := s.TextFlags(ctx, q, c)
	if err != nil {
		return nil, err
	}
	var status string
	if err := q.QueryRow(ctx, `SELECT status FROM identity.users WHERE id = $1`, l.PublisherID).Scan(&status); err != nil {
		return nil, err
	}
	if status != "active" {
		flags = append(flags, "publisherNotActive")
	}
	located, ok := s.loc.Dict().Resolve(c.Address.Pincode, c.Address.Locality)
	if !ok && c.Address.GPS == nil {
		flags = append(flags, "locationUnknown")
	}
	// Aliases naming another locality far away (section 6.5).
	if ok {
		for _, a := range c.Aliases {
			for _, p := range s.loc.Dict().Suggest(a, located.CityID, 1) {
				if p.Kind == "locality" && p.LocalityID != located.LocalityID && strings.EqualFold(p.Name, a) &&
					geo.DistanceKm(located.Lat, located.Lng, p.Lat, p.Lng) > 5 {
					flags = append(flags, "misleadingAlias:"+a)
				}
			}
		}
	}
	// Price sanity against the locality median for the category (5+ comparables).
	if rent := c.DisplayRentPaise(); rent != nil && ok && located.LocalityID != "" {
		var median *float64
		var n int
		if err := q.QueryRow(ctx, `SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY rent_paise), count(*)
			FROM search.listing_search WHERE locality_id = $1 AND category = $2 AND listing_id <> $3 AND rent_paise IS NOT NULL`,
			located.LocalityID, c.CategoryOr(), l.ID).Scan(&median, &n); err != nil {
			return nil, err
		}
		if median != nil && n >= 5 && (float64(*rent) < 0.3**median || float64(*rent) > 3**median) {
			flags = append(flags, "priceOutOfRange")
		}
	}
	// Possible duplicates: same address, same spot with the same category and
	// BHK, same photo or nearly the same name (MOD-04). One a moderator
	// already confirmed holds nothing again.
	dups, err := s.Duplicates(ctx, q, l.ID)
	if err != nil {
		return nil, err
	}
	flags = append(flags, duplicateFlags(dups)...)
	// MEDIA-07: a flagged photo holds the listing for a moderator, and so
	// does a photo whose check has not finished: nothing goes live unchecked.
	var flaggedPhotos, uncheckedPhotos int
	if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE safety_status = 'flagged'),
			count(*) FILTER (WHERE safety_status = 'pending' AND state = 'ready')
		FROM media.photos WHERE listing_id = $1`, l.ID).Scan(&flaggedPhotos, &uncheckedPhotos); err != nil {
		return nil, err
	}
	if flaggedPhotos > 0 {
		flags = append(flags, "photoSafety")
	}
	if uncheckedPhotos > 0 {
		flags = append(flags, "photoSafetyPending")
	}
	slices.Sort(flags)
	return slices.Compact(flags), nil
}

func words(ctx context.Context, q db.Querier, kind string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT phrase FROM content.word_lists WHERE kind = $1`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AutoLiveWorker makes a listing live when its wait ends, if it is still
// waiting, still clean and no moderator has decided.
type AutoLiveWorker struct {
	river.WorkerDefaults[AutoLiveArgs]
	S *Service
}

func (w *AutoLiveWorker) Work(ctx context.Context, job *river.Job[AutoLiveArgs]) error {
	s := w.S
	ch := &search.Changes{}
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var flags []string
		var at *time.Time
		var claimed *string
		err := tx.QueryRow(ctx, `SELECT flags, auto_live_at, claimed_by::text FROM moderation.queue WHERE listing_id = $1 FOR UPDATE`,
			job.Args.ListingID).Scan(&flags, &at, &claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(flags) > 0 || at == nil || at.After(s.d.Now()) || claimed != nil {
			return nil
		}
		l, err := s.listings.GetForUpdate(ctx, tx, job.Args.ListingID)
		if err != nil || l.Status != domain.PendingReview {
			return nil
		}
		// The mode may have changed during the wait, and a moderator may
		// have asked for documents.
		if auto, err := s.autoLiveAllowed(ctx, tx, l.PublisherID); err != nil || !auto {
			return err
		}
		if held, err := s.documentsRequested(ctx, tx, l.ID); err != nil || held {
			return err
		}
		// The checks run again: the world may have changed in the wait.
		if again, err := s.Checks(ctx, tx, l); err != nil {
			return err
		} else if len(again) > 0 {
			_, err := tx.Exec(ctx, `UPDATE moderation.queue SET flags = $2, auto_live_at = NULL WHERE listing_id = $1`, l.ID, again)
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO moderation.decisions (id, listing_id, decision, message, at) VALUES ($1, $2, 'approve', 'auto-live', $3)`,
			ids.New(), l.ID, s.d.Now()); err != nil {
			return err
		}
		return s.listings.Transition(ctx, tx, ch, l, domain.Live, "system", "")
	})
	if err == nil {
		ch.Publish(ctx, s.d.KV)
	}
	return err
}

// Staff decisions

// Decisions (bm admin ModerationDecision); all but approve need a reason code.
var Decisions = []string{"approve", "requestChanges", "reject", "askDocuments", "suspend", "banPublisher"}

// Decide applies a moderator's decision; every decision is audited by the
// caller and the publisher is notified (MOD-03).
func (s *Service) Decide(ctx context.Context, tx pgx.Tx, staffID, listingID, decision, reasonCode, message string,
	ban func(ctx context.Context, tx pgx.Tx, userID, reason string) error) error {
	if !slices.Contains(Decisions, decision) {
		return apperr.Field("decision", "Unknown decision.")
	}
	message = text.Clean(message)
	if text.Len(message) > 1000 {
		return apperr.Field("message", "At most 1,000 characters.")
	}
	label := ""
	if decision != "approve" {
		if err := tx.QueryRow(ctx, `SELECT label FROM content.reason_codes WHERE code = $1 AND active`, reasonCode).Scan(&label); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return apperr.Field("reasonCode", "Choose a reason.")
			}
			return err
		}
	}
	l, err := s.listings.GetForUpdate(ctx, tx, listingID)
	if err != nil {
		return err
	}
	note := label
	if message != "" {
		note = strings.TrimSpace(label + ". " + message)
	}
	ch := &search.Changes{}
	switch decision {
	case "approve":
		if l.Status != domain.PendingReview {
			return apperr.Msg(apperr.Conflict, "Only a listing waiting for review can be approved.")
		}
		// The moderator has seen the photos (the case shows the flagged and
		// the unchecked ones): the approval is their check. Tenants are
		// shown only photos that passed one.
		if _, err := tx.Exec(ctx, `UPDATE media.photos SET safety_status = 'ok', updated_at = $2
			WHERE listing_id = $1 AND state = 'ready' AND safety_status <> 'ok'`, l.ID, s.d.Now()); err != nil {
			return err
		}
		err = s.listings.Transition(ctx, tx, ch, l, domain.Live, "staff", "")
	case "requestChanges":
		err = s.listings.Transition(ctx, tx, ch, l, domain.ChangesRequested, "staff", note)
	case "reject":
		err = s.listings.Transition(ctx, tx, ch, l, domain.Rejected, "staff", note)
		if err == nil && s.RefundCheck != nil {
			err = s.RefundCheck(ctx, tx, l.PublisherID)
		}
	case "askDocuments":
		// The listing stays in the queue; the publisher is asked by push and email.
		if l.Status != domain.PendingReview {
			return apperr.Msg(apperr.Conflict, "Documents can be requested only during review.")
		}
		if _, err := tx.Exec(ctx, `UPDATE moderation.queue SET auto_live_at = NULL WHERE listing_id = $1`, l.ID); err != nil {
			return err
		}
		if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: l.PublisherID, Type: "listingStatus",
			Title: "Documents requested", Body: l.Content.Name + ": " + note + " Send them from My listings.",
			Data: map[string]string{"listingId": l.ID}}); err != nil {
			return err
		}
		err = notify.UserEmailTx(ctx, s.d, tx, l.PublisherID, "Documents requested for your listing",
			"Hello,\n\nTo review "+l.Content.Name+" we need a supporting document: "+note+"\n\nPlease open My listings in the BricksMela app, choose this listing and tap 'Send documents'. Documents are stored privately, seen only by our moderators and deleted 30 days after the decision.")
	case "suspend":
		err = s.listings.Transition(ctx, tx, ch, l, domain.Suspended, "staff", note)
	case "banPublisher":
		if ban == nil {
			return apperr.New(apperr.Forbidden)
		}
		err = ban(ctx, tx, l.PublisherID, note)
	}
	if err != nil {
		return err
	}
	if decision != "askDocuments" {
		if _, err := tx.Exec(ctx, `UPDATE moderation.documents SET decided_at = $2 WHERE listing_id = $1 AND decided_at IS NULL`,
			l.ID, s.d.Now()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO moderation.decisions (id, listing_id, staff_id, decision, reason_code, message, at)
		VALUES ($1, $2, $3, $4, nullif($5, ''), $6, $7)`, ids.New(), l.ID, staffID, decision, reasonCode, message, s.d.Now()); err != nil {
		return err
	}
	// After the commit: bumped before it, a search in the gap would cache
	// the old rows under the new version.
	db.AfterCommit(tx, func() { ch.Publish(ctx, s.d.KV) })
	return nil
}
