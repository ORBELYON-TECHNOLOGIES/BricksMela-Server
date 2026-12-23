package engagement

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/search"
)

// Reports queue (REPORT-01)

// ReportItem is one reported listing or review with its unresolved reports,
// for staff.
type ReportItem struct {
	Target      string         `json:"target"` // listing, review
	TargetID    string         `json:"targetId"`
	ListingID   string         `json:"listingId"`
	ListingName string         `json:"listingName"`
	ReviewText  *string        `json:"reviewText"`
	ItemStatus  string         `json:"itemStatus"` // the listing's or review's status now
	Status      string         `json:"status"`     // open, or underReview once hidden automatically
	Reporters   int            `json:"reporters"`
	Reasons     map[string]int `json:"reasons"`
	Notes       []string       `json:"notes"`
	FirstAt     time.Time      `json:"firstAt"`
	LastAt      time.Time      `json:"lastAt"`
}

// OpenReports lists reported items: those hidden automatically (Under
// review) first, then by reporters, oldest first.
func (s *Service) OpenReports(ctx context.Context) ([]ReportItem, error) {
	// A report whose item no longer exists (a review its author deleted, or
	// one removed with its listing or its author's account) has nothing left
	// to decide: it is left out, or one such row would fail the whole list.
	rows, err := s.d.Pool.Query(ctx, `SELECT r.target, r.target_id::text, r.status, r.reason, r.note, r.reporter_id::text, r.created_at,
			coalesce(l.id, rl.id)::text, coalesce(l.name, rl.name, ''), coalesce(l.status, rv.status, 'deleted'), rv.text
		FROM engagement.reports r
		LEFT JOIN listing.listings l ON r.target = 'listing' AND l.id = r.target_id
		LEFT JOIN engagement.reviews rv ON r.target = 'review' AND rv.id = r.target_id
		LEFT JOIN listing.listings rl ON rl.id = rv.listing_id
		WHERE r.status IN ('open', 'underReview') AND coalesce(l.id, rl.id) IS NOT NULL
		ORDER BY r.created_at LIMIT 5000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := map[string]*ReportItem{}
	var order []string
	reporters := map[string]map[string]bool{}
	for rows.Next() {
		var target, id, status, reason, note, reporter, listingID, name, itemStatus string
		var at time.Time
		var review *string
		if err := rows.Scan(&target, &id, &status, &reason, &note, &reporter, &at, &listingID, &name, &itemStatus, &review); err != nil {
			return nil, err
		}
		k := target + ":" + id
		it, ok := items[k]
		if !ok {
			it = &ReportItem{Target: target, TargetID: id, ListingID: listingID, ListingName: name, ReviewText: review,
				ItemStatus: itemStatus, Status: "open", Reasons: map[string]int{}, Notes: []string{}, FirstAt: at}
			items[k], reporters[k] = it, map[string]bool{}
			order = append(order, k)
		}
		if status == "underReview" {
			it.Status = status
		}
		it.Reasons[reason]++
		if note != "" && len(it.Notes) < 5 {
			it.Notes = append(it.Notes, note)
		}
		reporters[k][reporter] = true
		it.LastAt = at
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ReportItem, 0, len(order))
	for _, k := range order {
		it := items[k]
		it.Reporters = len(reporters[k])
		out = append(out, *it)
	}
	slices.SortStableFunc(out, func(a, b ReportItem) int {
		switch {
		case a.Status != b.Status && a.Status == "underReview":
			return -1
		case a.Status != b.Status:
			return 1
		case a.Reporters != b.Reporters:
			return b.Reporters - a.Reporters
		}
		return a.FirstAt.Compare(b.FirstAt)
	})
	return out, nil
}

// ReportDecisions are the outcomes of a report: action taken (the listing is
// rejected, the review stays hidden) or dismissed (no breach: the item is
// shown again).
var ReportDecisions = []string{"actionTaken", "dismissed"}

// DecideReport resolves every unresolved report of one item, tells each
// reporter the outcome and returns the search changes to publish after the
// transaction commits. reject removes a listing (the moderation decision
// with its reason code).
func (s *Service) DecideReport(ctx context.Context, tx pgx.Tx, staffID, target, targetID, decision string,
	reject func(listingID string) error) (*search.Changes, error) {
	if (target != "listing" && target != "review") || !slices.Contains(ReportDecisions, decision) {
		return nil, apperr.Field("decision", "Choose action taken or dismiss.")
	}
	if !ids.Valid(targetID) {
		return nil, apperr.New(apperr.NotFound)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT reporter_id::text FROM engagement.reports
		WHERE target = $1 AND target_id = $2 AND status IN ('open', 'underReview')`, target, targetID)
	if err != nil {
		return nil, err
	}
	var reporterIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		reporterIDs = append(reporterIDs, id)
	}
	rows.Close()
	if len(reporterIDs) == 0 {
		return nil, apperr.New(apperr.NotFound)
	}
	ch := &search.Changes{}
	name, err := s.applyReportDecision(ctx, tx, ch, target, targetID, decision, reject)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE engagement.reports SET status = $3, resolved_at = $4, decided_by = $5
		WHERE target = $1 AND target_id = $2 AND status IN ('open', 'underReview')`, target, targetID, decision, s.d.Now(), staffID); err != nil {
		return nil, err
	}
	// The reporter is told the outcome (REPORT-01), never who was involved.
	what := "the listing " + name
	if target == "review" {
		what = "a review on " + name
	}
	body := "Thank you for reporting " + what + ". We reviewed it and took action."
	if decision == "dismissed" {
		body = "Thank you for reporting " + what + ". We reviewed it and found that it follows our rules."
	}
	for _, id := range reporterIDs {
		if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: id, Type: "support", Title: "Your report", Body: body}); err != nil {
			return nil, err
		}
	}
	return ch, nil
}

// applyReportDecision changes the item and returns its listing's name.
func (s *Service) applyReportDecision(ctx context.Context, tx pgx.Tx, ch *search.Changes, target, targetID, decision string,
	reject func(listingID string) error) (string, error) {
	if target == "review" {
		var listingID, name string
		err := tx.QueryRow(ctx, `SELECT r.listing_id::text, l.name FROM engagement.reviews r JOIN listing.listings l ON l.id = r.listing_id
			WHERE r.id = $1 FOR UPDATE OF r`, targetID).Scan(&listingID, &name)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", apperr.New(apperr.NotFound)
		}
		if err != nil {
			return "", err
		}
		status := "hidden"
		if decision == "dismissed" {
			status = "visible"
		}
		if _, err := tx.Exec(ctx, `UPDATE engagement.reviews SET status = $2 WHERE id = $1`, targetID, status); err != nil {
			return "", err
		}
		return name, s.refreshRating(ctx, tx, ch, listingID)
	}
	l, err := s.listings.GetForUpdate(ctx, tx, targetID)
	if err != nil {
		return "", err
	}
	switch {
	case decision == "actionTaken" && (domain.Final(l.Status) || l.Status == domain.Draft):
		// The listing is already gone from every search for good (its
		// publisher deleted it, or it was rejected): there is nothing left
		// to remove, and the reports are closed as acted on.
	case decision == "actionTaken":
		if reject == nil {
			return "", apperr.New(apperr.Forbidden)
		}
		// A listing still visible (fewer reports than the threshold) is
		// suspended first: only a suspended or reviewed listing is rejected.
		if !domain.Allowed(l.Status, domain.Rejected) {
			if err := s.listings.Transition(ctx, tx, ch, l, domain.Suspended, "staff", ReportedNote); err != nil {
				return "", err
			}
		}
		if err := reject(l.ID); err != nil {
			return "", err
		}
	case l.Status == domain.Suspended && l.StatusNote != nil && *l.StatusNote == ReportedNote:
		// No breach: back to the status it had when the reports hid it.
		if err := s.listings.RestoreReported(ctx, tx, ch, l, "staff", "reports dismissed"); err != nil {
			return "", err
		}
	}
	return l.Content.Name, nil
}

// Review moderation (REVIEW-02)

// StaffReview is a review as moderators see it.
type StaffReview struct {
	ID          string    `json:"id"`
	ListingID   string    `json:"listingId"`
	ListingName string    `json:"listingName"`
	Author      string    `json:"author"`
	Stars       int       `json:"stars"`
	Text        string    `json:"text"`
	Status      string    `json:"status"` // visible, flagged, hidden
	Reply       *string   `json:"reply"`
	ReplyStatus *string   `json:"replyStatus"`
	CreatedAt   time.Time `json:"createdAt"`
}

// ReviewStatuses are the review and reply states staff can choose.
var ReviewStatuses = []string{"visible", "hidden"}

// StaffReviews lists reviews for moderators: "attention" (default) is every
// review or reply flagged for abusive words; or one status.
func (s *Service) StaffReviews(ctx context.Context, status, query string) ([]StaffReview, error) {
	if status == "" {
		status = "attention"
	}
	if status != "attention" && status != "flagged" && !slices.Contains(ReviewStatuses, status) {
		return nil, apperr.Field("status", "Unknown status.")
	}
	rows, err := s.d.Pool.Query(ctx, `SELECT r.id::text, r.listing_id::text, l.name, u.full_name, r.stars, r.text, r.status,
			r.reply_text, r.reply_status, r.created_at
		FROM engagement.reviews r JOIN listing.listings l ON l.id = r.listing_id JOIN identity.users u ON u.id = r.tenant_id
		WHERE r.withdrawn_at IS NULL AND ($1 = 'attention' AND (r.status = 'flagged' OR r.reply_status = 'flagged') OR r.status = $1)
			AND ($2 = '' OR l.name ILIKE '%' || $2 || '%' OR r.text ILIKE '%' || $2 || '%')
		ORDER BY r.created_at DESC LIMIT 200`, status, text.EscapeLike(query))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StaffReview{}
	for rows.Next() {
		var r StaffReview
		var full string
		if err := rows.Scan(&r.ID, &r.ListingID, &r.ListingName, &full, &r.Stars, &r.Text, &r.Status, &r.Reply, &r.ReplyStatus,
			&r.CreatedAt); err != nil {
			return nil, err
		}
		r.Author = DisplayName(full)
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetReviewVisibility shows or hides a review and/or its reply; the rating
// changes at once (hidden reviews leave the average).
func (s *Service) SetReviewVisibility(ctx context.Context, tx pgx.Tx, reviewID string, review, reply *string) (*search.Changes, error) {
	if !ids.Valid(reviewID) {
		return nil, apperr.New(apperr.NotFound)
	}
	if review == nil && reply == nil ||
		review != nil && !slices.Contains(ReviewStatuses, *review) || reply != nil && !slices.Contains(ReviewStatuses, *reply) {
		return nil, apperr.Field("status", "Choose visible or hidden.")
	}
	var listingID string
	var hasReply bool
	err := tx.QueryRow(ctx, `SELECT listing_id::text, reply_text IS NOT NULL FROM engagement.reviews
		WHERE id = $1 AND withdrawn_at IS NULL FOR UPDATE`, reviewID).
		Scan(&listingID, &hasReply)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.NotFound)
	}
	if err != nil {
		return nil, err
	}
	if reply != nil && !hasReply {
		return nil, apperr.Field("reply", "This review has no reply.")
	}
	if _, err := tx.Exec(ctx, `UPDATE engagement.reviews SET status = coalesce($2, status), reply_status = coalesce($3, reply_status)
		WHERE id = $1`, reviewID, review, reply); err != nil {
		return nil, err
	}
	ch := &search.Changes{}
	return ch, s.refreshRating(ctx, tx, ch, listingID)
}
