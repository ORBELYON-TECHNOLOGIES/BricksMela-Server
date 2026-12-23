package engagement

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/identity"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/search"
)

// Tag is a tenant's expression of interest (bm_api tagFromJson).
type Tag struct {
	LeadID        string     `json:"leadId"`
	ListingID     string     `json:"listingId"`
	ShareCall     bool       `json:"shareCall"`
	ShareWhatsApp bool       `json:"shareWhatsApp"`
	TaggedAt      time.Time  `json:"taggedAt"`
	Message       string     `json:"message"`
	RoomOptionID  *string    `json:"roomOptionId"`
	WithdrawnAt   *time.Time `json:"withdrawnAt"`
}

const tagColumns = `id::text, listing_id::text, share_call, share_whatsapp, created_at, message, room_option_id, withdrawn_at`

func scanTag(row pgx.Row) (*Tag, error) {
	t := &Tag{}
	err := row.Scan(&t.LeadID, &t.ListingID, &t.ShareCall, &t.ShareWhatsApp, &t.TaggedAt, &t.Message, &t.RoomOptionID, &t.WithdrawnAt)
	return t, err
}

func (s *Service) activeTag(ctx context.Context, q db.Querier, tenantID, listingID string) (*Tag, error) {
	t, err := scanTag(q.QueryRow(ctx, `SELECT `+tagColumns+` FROM engagement.leads
		WHERE tenant_id = $1 AND listing_id = $2 AND withdrawn_at IS NULL`, tenantID, listingID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return t, err
}

// TagRequest is what the tenant confirmed (TAG-01).
type TagRequest struct {
	ShareCall     bool    `json:"shareCall"`
	ShareWhatsApp bool    `json:"shareWhatsApp"`
	Message       string  `json:"message"`
	RoomOptionID  *string `json:"roomOptionId"`
	Consent       bool    `json:"consent"`
}

// CreateTag shares the tenant's display name and chosen contact with the
// publisher and creates a lead. Idempotent: ten rapid taps make one lead;
// a second active Tag on the same listing is ALREADY_TAGGED (TAG-02).
func (s *Service) CreateTag(ctx context.Context, p auth.Principal, listingID, key string, in TagRequest) (*Tag, error) {
	message, err := s.checkTagForm(p, in)
	if err != nil {
		return nil, err
	}
	hash, err := httpx.RequestHash(in, listingID)
	if err != nil {
		return nil, err
	}
	// A retry of the same Tag returns the same lead, before any limit applies.
	if t, err := s.tagByKey(ctx, p.UserID, key, hash); err == nil {
		return t, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	number, callNumber, user, err := s.tenantContact(ctx, p)
	if err != nil {
		return nil, err
	}
	var out *Tag
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		l, err := s.listings.GetForUpdate(ctx, tx, listingID)
		if err != nil {
			return err
		}
		if !domain.InSearch(l.Status) {
			return apperr.New(apperr.NotFound)
		}
		// A Tag is a lead for someone else's listing. On one's own it would
		// be a lead to oneself and, with it, the right to review it.
		if l.PublisherID == p.UserID {
			return apperr.Msg(apperr.Forbidden, "This is your own listing.")
		}
		optionLabel, err := roomOptionLabel(l, in.RoomOptionID)
		if err != nil {
			return err
		}
		if t, err := s.activeTag(ctx, tx, p.UserID, l.ID); err != nil {
			return err
		} else if t != nil {
			return apperr.New(apperr.AlreadyTagged)
		}
		if _, ok, err := s.d.KV.Daily(ctx, "fair:tag:"+p.UserID, s.d.S().Int(settings.FairTags)); err != nil {
			return err
		} else if !ok {
			return apperr.New(apperr.FairUseExceeded)
		}
		now := s.d.Now()
		id := ids.New()
		_, err = tx.Exec(ctx, `INSERT INTO engagement.leads (id, tenant_id, listing_id, publisher_id, room_option_id, room_option_label,
				display_name, number_enc, call_number_enc, share_call, share_whatsapp, message, consent_at, idempotency_key, created_at, updated_at,
				request_hash)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $13, $13, $15)`,
			id, p.UserID, l.ID, l.PublisherID, in.RoomOptionID, optionLabel, DisplayName(user.FullName),
			s.d.Cipher.Seal(number, "lead:"+id), callNumberEnc(s, callNumber, number, id), in.ShareCall, in.ShareWhatsApp, message, now, key, hash)
		if db.UniqueViolation(err, "leads_one_active") {
			return apperr.New(apperr.AlreadyTagged)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO engagement.lead_events (lead_id, status, at) VALUES ($1, 'fresh', $2)`, id, now); err != nil {
			return err
		}
		if err := Count(ctx, tx, l.ID, ist.Date(now), "tags"); err != nil {
			return err
		}
		// The push carries no number (AUTH-11); the lead is in the dashboard.
		if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: l.PublisherID, Type: "leads", Title: "New lead",
			Body: DisplayName(user.FullName) + " is interested in " + l.Content.Name + ".",
			Data: map[string]string{"leadId": id, "listingId": l.ID}}); err != nil {
			return err
		}
		out, err = scanTag(tx.QueryRow(ctx, `SELECT `+tagColumns+` FROM engagement.leads WHERE id = $1`, id))
		return err
	})
	if err != nil {
		// Two taps raced: the loser returns the winner's lead.
		if apperr.Is(err, apperr.AlreadyTagged) {
			if t, e := s.tagByKey(ctx, p.UserID, key, hash); e == nil {
				return t, nil
			}
		}
		return nil, err
	}
	return out, nil
}

// tagByKey is the lead already made with this key (pgx.ErrNoRows when there
// is none); a key first used for a different request is refused.
func (s *Service) tagByKey(ctx context.Context, tenantID, key string, hash []byte) (*Tag, error) {
	var stored []byte
	if err := s.d.Pool.QueryRow(ctx, `SELECT request_hash FROM engagement.leads WHERE tenant_id = $1 AND idempotency_key = $2`,
		tenantID, key).Scan(&stored); err != nil {
		return nil, err
	}
	if err := httpx.SameRequest(stored, hash); err != nil {
		return nil, err
	}
	return scanTag(s.d.Pool.QueryRow(ctx, `SELECT `+tagColumns+` FROM engagement.leads WHERE tenant_id = $1 AND idempotency_key = $2`,
		tenantID, key))
}

// checkTagForm: tenants only, Tag switched on, consent given, a contact
// method chosen and a short message without contact details.
func (s *Service) checkTagForm(p auth.Principal, in TagRequest) (string, error) {
	if p.Role != "tenant" {
		return "", apperr.New(apperr.Forbidden)
	}
	if err := s.d.Feature(settings.FeatureTag); err != nil {
		return "", err
	}
	if !in.Consent {
		return "", apperr.Field("consent", "Please confirm what will be shared.")
	}
	if !in.ShareCall && !in.ShareWhatsApp {
		return "", apperr.Field("shareCall", "Choose call, WhatsApp or both.")
	}
	message := text.Scrub(text.Clean(in.Message))
	if text.Len(message) > 500 {
		return "", apperr.Field("message", "At most 500 characters.")
	}
	return message, nil
}

// tenantContact: an active account within the Tag rate, with an active
// tenant plan and a verified number; returns the WhatsApp and calling numbers.
func (s *Service) tenantContact(ctx context.Context, p auth.Principal) (string, string, *identity.User, error) {
	if err := s.ids.RequireActive(ctx, p.UserID); err != nil {
		return "", "", nil, err
	}
	if err := s.d.Limit(ctx, "tag", s.d.S().Int(settings.RateTag)); err != nil {
		return "", "", nil, err
	}
	if ok, err := s.ent.Active(ctx, s.d.Pool, p.UserID, "tenant"); err != nil {
		return "", "", nil, err
	} else if !ok {
		return "", "", nil, apperr.New(apperr.PlanRequired)
	}
	number, err := s.ids.VerifiedNumber(ctx, s.d.Pool, p.UserID)
	if err != nil {
		return "", "", nil, err
	}
	if number == "" {
		return "", "", nil, apperr.New(apperr.NumberNotVerified)
	}
	callNumber, err := s.ids.CallNumber(ctx, s.d.Pool, p.UserID)
	if err != nil {
		return "", "", nil, err
	}
	user, err := s.ids.Load(ctx, s.d.Pool, p.UserID)
	if err != nil {
		return "", "", nil, err
	}
	return number, callNumber, user, nil
}

// roomOptionLabel names the chosen PG / hostel room option, if any.
func roomOptionLabel(l *listing.Listing, optionID *string) (*string, error) {
	if optionID == nil {
		return nil, nil
	}
	o := l.Content.RoomOption(*optionID)
	if o == nil {
		return nil, apperr.Field("roomOptionId", "Unknown room option.")
	}
	if o.Sharing == nil {
		return nil, nil
	}
	lbl := domain.SharingLabel(*o.Sharing)
	return &lbl, nil
}

// callNumberEnc seals the separate calling number for a lead, or nil when
// calls go to the WhatsApp number.
func callNumberEnc(s *Service, call, whatsapp, leadID string) []byte {
	if call == "" || call == whatsapp {
		return nil
	}
	return s.d.Cipher.Seal(call, "lead-call:"+leadID)
}

// WithdrawTag hides the tenant's contact from the publisher (TAG-02).
func (s *Service) WithdrawTag(ctx context.Context, p auth.Principal, listingID string) error {
	if !ids.Valid(listingID) {
		return apperr.New(apperr.NotFound)
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		now := s.d.Now()
		var id string
		err := tx.QueryRow(ctx, `UPDATE engagement.leads SET withdrawn_at = $3, updated_at = $3
			WHERE tenant_id = $1 AND listing_id = $2 AND withdrawn_at IS NULL RETURNING id::text`, p.UserID, listingID, now).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.NotFound)
		}
		return err
	})
}

// Tagged is the tenant's Tagged tab.
func (s *Service) Tagged(ctx context.Context, p auth.Principal) ([]map[string]any, error) {
	rows, err := s.d.Pool.Query(ctx, `SELECT `+tagColumns+` FROM engagement.leads WHERE tenant_id = $1
		AND created_at > $2 ORDER BY created_at DESC LIMIT 200`, p.UserID, s.d.Now().AddDate(-1, 0, 0))
	if err != nil {
		return nil, err
	}
	var tags []*Tag
	for rows.Next() {
		t, err := scanTag(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		tags = append(tags, t)
	}
	rows.Close()
	// Previews and ratings for every Tag in two queries, not two per Tag.
	listingIDs := make([]string, 0, len(tags))
	for _, t := range tags {
		listingIDs = append(listingIDs, t.ListingID)
	}
	list, err := s.previews(ctx, listingIDs)
	if err != nil {
		return nil, err
	}
	previews := make(map[string]search.Preview, len(list))
	for _, pv := range list {
		previews[pv.ID] = pv
	}
	ratings := map[string]int{}
	rr, err := s.d.Pool.Query(ctx, `SELECT listing_id::text, stars FROM engagement.reviews
		WHERE tenant_id = $1 AND listing_id = ANY ($2::uuid[]) AND withdrawn_at IS NULL`,
		p.UserID, listingIDs)
	if err != nil {
		return nil, err
	}
	for rr.Next() {
		var id string
		var stars int
		if err := rr.Scan(&id, &stars); err != nil {
			rr.Close()
			return nil, err
		}
		ratings[id] = stars
	}
	rr.Close()
	out := []map[string]any{}
	for _, t := range tags {
		pv, ok := previews[t.ListingID]
		if !ok {
			continue
		}
		var rating *int
		if r, ok := ratings[t.ListingID]; ok {
			rating = &r
		}
		out = append(out, map[string]any{"tag": t, "preview": pv, "myRating": rating})
	}
	return out, nil
}

// Reviews

// Review is one review (bm_api reviewFromJson).
type Review struct {
	ID          string       `json:"id"`
	ListingID   string       `json:"listingId"`
	ListingName string       `json:"listingName"`
	AuthorName  string       `json:"authorName"`
	Stars       int          `json:"stars"`
	Text        string       `json:"text"`
	CreatedAt   time.Time    `json:"createdAt"`
	IsMine      bool         `json:"isMine"`
	Reply       *ReviewReply `json:"reply"`
}

// ReviewReply is the publisher's reply to a review.
type ReviewReply struct {
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

const reviewSelect = `SELECT r.id::text, r.listing_id::text, l.name, u.full_name, r.stars, r.text, r.created_at, r.tenant_id::text,
	CASE WHEN r.reply_status = 'visible' THEN r.reply_text END, r.reply_at
	FROM engagement.reviews r JOIN listing.listings l ON l.id = r.listing_id JOIN identity.users u ON u.id = r.tenant_id`

func scanReviews(rows pgx.Rows, viewerID string) ([]Review, error) {
	defer rows.Close()
	out := []Review{}
	for rows.Next() {
		var r Review
		var tenant string
		var reply *string
		var replyAt *time.Time
		if err := rows.Scan(&r.ID, &r.ListingID, &r.ListingName, &r.AuthorName, &r.Stars, &r.Text, &r.CreatedAt, &tenant, &reply, &replyAt); err != nil {
			return nil, err
		}
		r.AuthorName = DisplayName(r.AuthorName)
		r.IsMine = viewerID != "" && tenant == viewerID
		if reply != nil && replyAt != nil {
			r.Reply = &ReviewReply{Text: *reply, At: *replyAt}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) listingReviews(ctx context.Context, q db.Querier, listingID, viewerID string) ([]Review, error) {
	rows, err := q.Query(ctx, reviewSelect+` WHERE r.listing_id = $1 AND r.withdrawn_at IS NULL AND (r.status = 'visible' OR r.tenant_id::text = $2)
		ORDER BY r.created_at DESC LIMIT 50`, listingID, viewerID)
	if err != nil {
		return nil, err
	}
	return scanReviews(rows, viewerID)
}

// SaveReview writes or edits the tenant's review: 1 to 5 stars and up to 500
// characters, only with an active plan and a confirmed, not withdrawn Tag
// (BR-23). Contact details are removed; abusive words flag it for moderators.
func (s *Service) SaveReview(ctx context.Context, p auth.Principal, listingID string, stars int, body string) (*Review, error) {
	if p.Role != "tenant" {
		return nil, apperr.New(apperr.Forbidden)
	}
	if !ids.Valid(listingID) {
		return nil, apperr.New(apperr.NotFound)
	}
	if err := s.d.Feature(settings.FeatureReviews); err != nil {
		return nil, err
	}
	// SEC-08: reviews are rate limited like every other write.
	if err := s.d.Limit(ctx, "review", reviewWritesPerMinute); err != nil {
		return nil, err
	}
	if stars < 1 || stars > 5 {
		return nil, apperr.Field("stars", "Give 1 to 5 stars.")
	}
	body = text.Scrub(text.Clean(body))
	if text.Len(body) > 500 {
		return nil, apperr.Field("text", "At most 500 characters.")
	}
	if ok, err := s.ent.Active(ctx, s.d.Pool, p.UserID, "tenant"); err != nil {
		return nil, err
	} else if !ok {
		return nil, apperr.New(apperr.PlanRequired)
	}
	if _, ok, err := s.d.KV.Daily(ctx, "reviews:"+p.UserID, s.d.S().Int(settings.RateReviewsDay)); err != nil {
		return nil, err
	} else if !ok {
		return nil, apperr.New(apperr.DailyLimit)
	}
	abusive, err := wordList(ctx, s.d.Pool, "abusive")
	if err != nil {
		return nil, err
	}
	status := "visible"
	if _, hit := text.ContainsPhrase(body, abusive); hit {
		status = "flagged"
	}
	var out *Review
	ch := &search.Changes{}
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		tag, err := s.activeTag(ctx, tx, p.UserID, listingID)
		if err != nil {
			return err
		}
		if tag == nil {
			return apperr.Msg(apperr.Forbidden, "You can review a property after you Tag it.")
		}
		now := s.d.Now()
		// A review staff hid does not come back by being written again,
		// whether it was edited or deleted first (the deleted one is kept
		// as withdrawn): the new text waits for staff.
		var stored string
		err = tx.QueryRow(ctx, `INSERT INTO engagement.reviews (id, listing_id, tenant_id, lead_id, stars, text, status, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8)
			ON CONFLICT (listing_id, tenant_id) DO UPDATE SET stars = excluded.stars, text = excluded.text,
				status = CASE WHEN engagement.reviews.status = 'hidden' THEN 'flagged' ELSE excluded.status END,
				lead_id = excluded.lead_id, updated_at = excluded.updated_at, withdrawn_at = NULL
			RETURNING status`,
			ids.New(), listingID, p.UserID, tag.LeadID, stars, body, status, now).Scan(&stored)
		if err != nil {
			return err
		}
		if err := s.refreshRating(ctx, tx, ch, listingID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, reviewSelect+` WHERE r.listing_id = $1 AND r.tenant_id = $2`, listingID, p.UserID)
		if err != nil {
			return err
		}
		list, err := scanReviews(rows, p.UserID)
		if err != nil || len(list) == 0 {
			return err
		}
		out = &list[0]
		// The publisher hears of a review that is shown. One that waits for
		// staff is not announced: it may never be shown.
		if stored != "visible" {
			return nil
		}
		var publisher, name string
		if err := tx.QueryRow(ctx, `SELECT publisher_id::text, name FROM listing.listings WHERE id = $1`, listingID).Scan(&publisher, &name); err != nil {
			return err
		}
		return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: publisher, Type: "reviews", Title: "New review",
			Body: name + " received a " + itoa(stars) + "-star review.", Data: map[string]string{"listingId": listingID}})
	})
	if err == nil {
		ch.Publish(ctx, s.d.KV)
	}
	return out, err
}

// DeleteReview removes the tenant's own review (always allowed).
func (s *Service) DeleteReview(ctx context.Context, p auth.Principal, listingID string) error {
	if !ids.Valid(listingID) {
		return apperr.New(apperr.NotFound)
	}
	ch := &search.Changes{}
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM engagement.reviews
			WHERE listing_id = $1 AND tenant_id = $2 AND status <> 'hidden' AND withdrawn_at IS NULL`, listingID, p.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// A review staff hid is deleted for its author and everyone
			// else: the text and the reply go. The empty row stays, so that
			// writing the review again does not undo the staff's decision.
			tag, err = tx.Exec(ctx, `UPDATE engagement.reviews SET withdrawn_at = $3, updated_at = $3, text = '',
					reply_text = NULL, reply_at = NULL, reply_status = NULL
				WHERE listing_id = $1 AND tenant_id = $2 AND status = 'hidden' AND withdrawn_at IS NULL`, listingID, p.UserID, s.d.Now())
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return apperr.New(apperr.NotFound)
			}
		}
		return s.refreshRating(ctx, tx, ch, listingID)
	})
	if err == nil {
		ch.Publish(ctx, s.d.KV)
	}
	return err
}

// Reply posts or edits the publisher's one public reply (up to 500 characters).
func (s *Service) Reply(ctx context.Context, p auth.Principal, reviewID, body string) (*Review, error) {
	if err := s.d.Feature(settings.FeatureReplies); err != nil {
		return nil, err
	}
	if err := s.d.Limit(ctx, "review", reviewWritesPerMinute); err != nil {
		return nil, err
	}
	if !ids.Valid(reviewID) {
		return nil, apperr.New(apperr.NotFound)
	}
	body = text.Scrub(text.Clean(body))
	if body == "" || text.Len(body) > 500 {
		return nil, apperr.Field("text", "Write 1 to 500 characters.")
	}
	abusive, err := wordList(ctx, s.d.Pool, "abusive")
	if err != nil {
		return nil, err
	}
	status := "visible"
	if _, hit := text.ContainsPhrase(body, abusive); hit {
		status = "flagged"
	}
	var out *Review
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var publisher string
		err := tx.QueryRow(ctx, `SELECT l.publisher_id::text FROM engagement.reviews r JOIN listing.listings l ON l.id = r.listing_id
			WHERE r.id = $1 AND r.withdrawn_at IS NULL FOR UPDATE OF r`, reviewID).Scan(&publisher)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && publisher != p.UserID) {
			return apperr.New(apperr.NotFound)
		}
		if err != nil {
			return err
		}
		// A reply staff hid does not come back by being written again: the
		// new text waits for staff.
		if _, err := tx.Exec(ctx, `UPDATE engagement.reviews SET reply_text = $2, reply_at = $3,
				reply_status = CASE WHEN reply_status = 'hidden' THEN 'flagged' ELSE $4 END WHERE id = $1`,
			reviewID, body, s.d.Now(), status); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, reviewSelect+` WHERE r.id = $1`, reviewID)
		if err != nil {
			return err
		}
		list, err := scanReviews(rows, "")
		if err == nil && len(list) > 0 {
			out = &list[0]
			if status != "visible" {
				out.Reply = &ReviewReply{Text: body, At: s.d.Now()}
			}
		}
		return err
	})
	return out, err
}

// refreshRating recomputes a listing's rating from visible reviews and keeps
// search in step.
func (s *Service) refreshRating(ctx context.Context, tx pgx.Tx, ch *search.Changes, listingID string) error {
	// The listing is locked before its reviews are counted. Counted first,
	// two reviews saved at the same moment would each wait for the other's
	// lock holding a count that leaves the other review out, and the later
	// one would write a rating of one review for a listing that has two.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM listing.listings WHERE id = $1 FOR UPDATE`, listingID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE listing.listings l SET rating_avg = coalesce(r.avg, 0), rating_count = r.n
		FROM (SELECT avg(stars)::numeric(3,2) AS avg, count(*) AS n FROM engagement.reviews WHERE listing_id = $1 AND status = 'visible') r
		WHERE l.id = $1`, listingID); err != nil {
		return err
	}
	l, err := s.listings.GetForUpdate(ctx, tx, listingID)
	if err != nil {
		return nil
	}
	if domain.InSearch(l.Status) {
		return s.listings.Sync(ctx, tx, ch, l)
	}
	return nil
}

// Reports

// ReportedNote marks a listing suspended by user reports, so dismissing the
// reports restores exactly those.
const ReportedNote = "Reported by several users; under review."

var reportReasons = []string{"fake", "rented", "wrongDetails", "wrongLocation", "duplicate", "offensive", "brokerNotDisclosed", "discriminatoryRule", "other"}

// Report files a report. 3 reports from different users within 7 days
// suspend the item until a moderator decides (section 6.6).
func (s *Service) Report(ctx context.Context, p auth.Principal, target, targetID, reason, note string) error {
	if target != "listing" && target != "review" {
		return apperr.Field("target", "Unknown target.")
	}
	if !domain.In(reason, reportReasons) {
		return apperr.Field("reason", "Choose a reason.")
	}
	if !ids.Valid(targetID) {
		return apperr.New(apperr.NotFound)
	}
	note = text.Scrub(text.Clean(note))
	if text.Len(note) > 500 {
		return apperr.Field("note", "At most 500 characters.")
	}
	if _, ok, err := s.d.KV.Daily(ctx, "reports:"+p.UserID, s.d.S().Int(settings.RateReportsDay)); err != nil {
		return err
	} else if !ok {
		return apperr.New(apperr.DailyLimit)
	}
	ch := &search.Changes{}
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var exists bool
		q := `SELECT EXISTS (SELECT 1 FROM listing.listings WHERE id = $1 AND status <> 'deleted' AND publisher_id <> $2)`
		if target == "review" {
			q = `SELECT EXISTS (SELECT 1 FROM engagement.reviews WHERE id = $1 AND tenant_id <> $2 AND withdrawn_at IS NULL)`
		}
		if err := tx.QueryRow(ctx, q, targetID, p.UserID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return apperr.New(apperr.NotFound)
		}
		// One report of an item at a time: two arriving together would each
		// count without the other's row, and the threshold that hides the
		// item (REPORT-01) would be passed without anything happening.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "report:"+target+":"+targetID); err != nil {
			return err
		}
		now := s.d.Now()
		tag, err := tx.Exec(ctx, `INSERT INTO engagement.reports (id, target, target_id, reporter_id, reason, note, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (target, target_id, reporter_id) WHERE status IN ('open', 'underReview') DO NOTHING`,
			ids.New(), target, targetID, p.UserID, reason, note, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil // already reported and still open: counted once
		}
		st := s.d.S()
		var reporters int
		if err := tx.QueryRow(ctx, `SELECT count(DISTINCT reporter_id) FROM engagement.reports
			WHERE target = $1 AND target_id = $2 AND created_at > $3 AND status IN ('open', 'underReview')`,
			target, targetID, now.AddDate(0, 0, -st.Int(settings.ReportWindowDays))).Scan(&reporters); err != nil {
			return err
		}
		if reporters < st.Int(settings.ReportThreshold) {
			return nil
		}
		// The item is now hidden until staff decide: its reports are Under
		// review and lead the staff Reports queue (REPORT-01).
		if _, err := tx.Exec(ctx, `UPDATE engagement.reports SET status = 'underReview'
			WHERE target = $1 AND target_id = $2 AND status = 'open'`, target, targetID); err != nil {
			return err
		}
		if target == "review" {
			_, err := tx.Exec(ctx, `UPDATE engagement.reviews SET status = 'hidden' WHERE id = $1 AND status = 'visible'`, targetID)
			if err != nil {
				return err
			}
			var listingID string
			if err := tx.QueryRow(ctx, `SELECT listing_id::text FROM engagement.reviews WHERE id = $1`, targetID).Scan(&listingID); err != nil {
				return err
			}
			return s.refreshRating(ctx, tx, ch, listingID)
		}
		l, err := s.listings.GetForUpdate(ctx, tx, targetID)
		if err != nil {
			return err
		}
		if !domain.Allowed(l.Status, domain.Suspended) || l.Status == domain.Draft {
			return nil
		}
		return s.listings.Transition(ctx, tx, ch, l, domain.Suspended, "system", ReportedNote)
	})
	if err == nil {
		ch.Publish(ctx, s.d.KV)
	}
	return err
}

func wordList(ctx context.Context, q db.Querier, kind string) ([]string, error) {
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

func itoa(n int) string {
	if n >= 0 && n < 10 {
		return string(rune('0' + n))
	}
	return "many"
}

// reviewWritesPerMinute caps reviews, edits and replies per account (SEC-08).
const reviewWritesPerMinute = 10
