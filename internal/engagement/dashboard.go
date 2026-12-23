package engagement

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/text"
)

// Lead statuses (bm_api LeadStatus), settable in any order (section 3.3).
var leadStatuses = []string{"fresh", "contacted", "visitScheduled", "negotiation", "converted", "closed"}

// Lead is a confirmed Tag as the publisher sees it (bm_api leadFromJson). The
// tenant's number appears only here, and only while the Tag is not withdrawn.
type Lead struct {
	ID              string      `json:"id"`
	ListingID       string      `json:"listingId"`
	ListingName     string      `json:"listingName"`
	TenantName      string      `json:"tenantName"`
	ShareCall       bool        `json:"shareCall"`
	ShareWhatsApp   bool        `json:"shareWhatsApp"`
	CreatedAt       time.Time   `json:"createdAt"`
	Status          string      `json:"status"`
	Phone           *string     `json:"phone"`    // for calls
	WhatsApp        *string     `json:"whatsapp"` // WhatsApp-verified number
	Message         string      `json:"message"`
	RoomOptionLabel *string     `json:"roomOptionLabel"`
	VisitAt         *time.Time  `json:"visitAt"`
	Notes           string      `json:"notes"`
	History         []LeadEvent `json:"history"`
}

// LeadEvent is one status a lead was given, and when.
type LeadEvent struct {
	Status string    `json:"status"`
	At     time.Time `json:"at"`
}

func (s *Service) leads(ctx context.Context, q db.Querier, publisherID, onlyID string) ([]Lead, error) {
	rows, err := q.Query(ctx, `SELECT d.id::text, d.listing_id::text, l.name, d.display_name, d.share_call, d.share_whatsapp,
			d.created_at, d.status, d.number_enc, d.call_number_enc, d.message, d.room_option_label, d.visit_at, d.owner_notes
		FROM engagement.leads d JOIN listing.listings l ON l.id = d.listing_id
		WHERE d.publisher_id = $1 AND d.withdrawn_at IS NULL AND ($2 = '' OR d.id::text = $2)
		ORDER BY d.created_at DESC LIMIT 1000`, publisherID, onlyID)
	if err != nil {
		return nil, err
	}
	var out []Lead
	var leadIDs []string
	for rows.Next() {
		var ld Lead
		var enc, callEnc []byte
		if err := rows.Scan(&ld.ID, &ld.ListingID, &ld.ListingName, &ld.TenantName, &ld.ShareCall, &ld.ShareWhatsApp,
			&ld.CreatedAt, &ld.Status, &enc, &callEnc, &ld.Message, &ld.RoomOptionLabel, &ld.VisitAt, &ld.Notes); err != nil {
			rows.Close()
			return nil, err
		}
		// The publisher receives only what the tenant chose to share
		// (TAG-01). The apps read "phone" as the number to contact and show
		// a lead without one as withdrawn, so it is always filled: with the
		// calling number when calls are shared, otherwise with the WhatsApp
		// number. A separate calling number is never sent for a lead shared
		// on WhatsApp only, nor the WhatsApp number for one shared for calls
		// only when the tenant has a separate calling number.
		var whatsapp, calling *string
		if n, err := s.d.Cipher.Open(enc, "lead:"+ld.ID); err == nil {
			number := "+91" + n
			whatsapp, calling = &number, &number
		}
		if callEnc != nil {
			// The tenant has a separate calling number. If it cannot be
			// read, there is no calling number: the WhatsApp number does
			// not stand in for it.
			calling = nil
			if n, err := s.d.Cipher.Open(callEnc, "lead-call:"+ld.ID); err == nil {
				number := "+91" + n
				calling = &number
			}
		}
		switch {
		case ld.ShareCall && ld.ShareWhatsApp:
			ld.Phone, ld.WhatsApp = calling, whatsapp
			if calling == nil {
				ld.Phone = whatsapp
			}
		case ld.ShareCall:
			ld.Phone = calling
		default:
			ld.Phone, ld.WhatsApp = whatsapp, whatsapp
		}
		ld.History = []LeadEvent{}
		out = append(out, ld)
		leadIDs = append(leadIDs, ld.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(leadIDs) == 0 {
		return []Lead{}, nil
	}
	ev, err := q.Query(ctx, `SELECT lead_id::text, status, at FROM engagement.lead_events WHERE lead_id = ANY ($1::uuid[]) ORDER BY at`, leadIDs)
	if err != nil {
		return nil, err
	}
	defer ev.Close()
	index := map[string]int{}
	for i, ld := range out {
		index[ld.ID] = i
	}
	for ev.Next() {
		var id string
		var e LeadEvent
		if err := ev.Scan(&id, &e.Status, &e.At); err != nil {
			return nil, err
		}
		out[index[id]].History = append(out[index[id]].History, e)
	}
	return out, ev.Err()
}

// UpdateLead sets status, visit time or private notes. Leads cannot be
// exported (privacy, section 3.3).
func (s *Service) UpdateLead(ctx context.Context, p auth.Principal, leadID string, status *string, visitAt *time.Time, clearVisit bool, notes *string) (*Lead, error) {
	if !ids.Valid(leadID) {
		return nil, apperr.New(apperr.NotFound)
	}
	if status != nil && !contains(leadStatuses, *status) {
		return nil, apperr.Field("status", "Unknown status.")
	}
	if notes != nil {
		n := text.Clean(*notes)
		if text.Len(n) > 2000 {
			return nil, apperr.Field("notes", "At most 2,000 characters.")
		}
		notes = &n
	}
	var out *Lead
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var current string
		err := tx.QueryRow(ctx, `SELECT status FROM engagement.leads WHERE id = $1 AND publisher_id = $2 AND withdrawn_at IS NULL FOR UPDATE`,
			leadID, p.UserID).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.NotFound)
		}
		if err != nil {
			return err
		}
		now := s.d.Now()
		if status != nil && *status != current {
			if _, err := tx.Exec(ctx, `UPDATE engagement.leads SET status = $2, updated_at = $3 WHERE id = $1`, leadID, *status, now); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO engagement.lead_events (lead_id, status, at) VALUES ($1, $2, $3)`, leadID, *status, now); err != nil {
				return err
			}
		}
		if visitAt != nil || clearVisit {
			if _, err := tx.Exec(ctx, `UPDATE engagement.leads SET visit_at = $2, updated_at = $3 WHERE id = $1`, leadID, visitAt, now); err != nil {
				return err
			}
		}
		if notes != nil {
			if _, err := tx.Exec(ctx, `UPDATE engagement.leads SET owner_notes = $2, updated_at = $3 WHERE id = $1`, leadID, *notes, now); err != nil {
				return err
			}
		}
		list, err := s.leads(ctx, tx, p.UserID, leadID)
		if err == nil && len(list) == 1 {
			out = &list[0]
		}
		return err
	})
	return out, err
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Overview is the dashboard summary (bm_api overviewFromJson).
func (s *Service) Overview(ctx context.Context, p auth.Principal) (map[string]any, error) {
	var live, fresh, pending int
	var avg float64
	var count int
	err := s.d.Pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM listing.listings WHERE publisher_id = $1 AND status IN ('live', 'liveNotConfirmed')),
			(SELECT count(*) FROM engagement.leads WHERE publisher_id = $1 AND status = 'fresh' AND withdrawn_at IS NULL),
			(SELECT count(*) FROM listing.listings WHERE publisher_id = $1 AND (status IN ('liveNotConfirmed', 'pausedNotConfirmed')
				OR (status = 'live' AND reminder_sent_at IS NOT NULL))),
			coalesce((SELECT avg(r.stars)::float8 FROM engagement.reviews r JOIN listing.listings l ON l.id = r.listing_id
				WHERE l.publisher_id = $1 AND r.status = 'visible'), 0),
			(SELECT count(*) FROM engagement.reviews r JOIN listing.listings l ON l.id = r.listing_id
				WHERE l.publisher_id = $1 AND r.status = 'visible')`, p.UserID).Scan(&live, &fresh, &pending, &avg, &count)
	if err != nil {
		return nil, err
	}
	var views int
	if err := s.d.Pool.QueryRow(ctx, `SELECT coalesce(sum(s.views), 0) FROM analytics.daily_stats s
		JOIN listing.listings l ON l.id = s.listing_id WHERE l.publisher_id = $1 AND s.day >= $2`,
		p.UserID, ist.Date(s.d.Now()).AddDate(0, 0, -6)).Scan(&views); err != nil {
		return nil, err
	}
	ent, err := s.ent.Get(ctx, s.d.Pool, p.UserID, "publisher")
	if err != nil {
		return nil, err
	}
	return map[string]any{"liveListings": live, "newLeads": fresh, "viewsThisWeek": views,
		"ratingAvg": float64(int(avg*10+0.5)) / 10, "ratingCount": count, "entitlement": ent, "pendingAvailability": pending}, nil
}

// Analytics is views, unique viewers, favourites, number taps and Tags per
// day for the last N days (up to 12 months), for one listing or all.
func (s *Service) Analytics(ctx context.Context, p auth.Principal, days int, listingID string) (map[string]any, error) {
	if days < 1 || days > 366 {
		return nil, apperr.Field("days", "Choose 1 to 366 days.")
	}
	if listingID != "" && !ids.Valid(listingID) {
		return nil, apperr.New(apperr.NotFound)
	}
	from := ist.Date(s.d.Now()).AddDate(0, 0, -(days - 1))
	rows, err := s.d.Pool.Query(ctx, `SELECT s.day, sum(s.views), sum(s.unique_viewers), sum(s.favourites), sum(s.number_taps), sum(s.tags)
		FROM analytics.daily_stats s JOIN listing.listings l ON l.id = s.listing_id
		WHERE l.publisher_id = $1 AND s.day >= $2 AND ($3 = '' OR s.listing_id::text = $3)
		GROUP BY s.day`, p.UserID, from, listingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	series := [5][]int{}
	for i := range series {
		series[i] = make([]int, days)
	}
	for rows.Next() {
		var day time.Time
		var v [5]int
		if err := rows.Scan(&day, &v[0], &v[1], &v[2], &v[3], &v[4]); err != nil {
			return nil, err
		}
		i := int(ist.Date(day).Sub(from).Hours()/24 + 0.5)
		if i < 0 || i >= days {
			continue
		}
		for k := range v {
			series[k][i] = v[k]
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return map[string]any{"from": from.UTC(), "views": series[0], "uniqueViewers": series[1], "favourites": series[2],
		"numberTaps": series[3], "tags": series[4]}, nil
}

// PublisherReviews are the reviews of the publisher's listings.
func (s *Service) PublisherReviews(ctx context.Context, p auth.Principal) ([]Review, error) {
	rows, err := s.d.Pool.Query(ctx, reviewSelect+` WHERE l.publisher_id = $1 AND r.status = 'visible' ORDER BY r.created_at DESC LIMIT 500`, p.UserID)
	if err != nil {
		return nil, err
	}
	return scanReviews(rows, "")
}

// HTTP

const appCheckHeader = "X-Firebase-AppCheck"

// Mount registers the tenant and publisher dashboard routes.
func (s *Service) Mount(r chi.Router) {
	r.Get("/listings/{id}", httpx.H(s.handleListing))
	r.Post("/listings/{id}/reveal-number", httpx.H(s.handleReveal))
	r.Post("/listings/{id}/tag", httpx.H(s.handleTag))
	r.Delete("/listings/{id}/tag", httpx.H(s.handleWithdraw))
	r.Post("/listings/{id}/reviews", httpx.H(s.handleReview))
	r.Delete("/listings/{id}/reviews", httpx.H(s.handleDeleteReview))
	r.Post("/reviews/{id}/reply", httpx.H(s.handleReply))
	r.Post("/reports", httpx.H(s.handleReport))

	r.Get("/me/favourites", httpx.H(s.handleFavourites))
	r.Post("/me/favourites", httpx.H(s.handleAddFavourite))
	r.Delete("/me/favourites", httpx.H(s.handleRemoveFavourite))
	r.Get("/me/compare", httpx.H(s.handleCompare))
	r.Get("/me/recently-viewed", httpx.H(s.handleRecentlyViewed))
	r.Get("/me/dashboard/tagged", httpx.H(s.handleTagged))

	r.Get("/me/dashboard/overview", httpx.H(s.handleOverview))
	r.Get("/me/dashboard/analytics", httpx.H(s.handleAnalytics))
	r.Get("/me/dashboard/reviews", httpx.H(s.handlePublisherReviews))
	r.Get("/me/dashboard/leads", httpx.H(s.handleLeads))
	r.Patch("/me/leads/{id}", httpx.H(s.handleUpdateLead))
}

func (s *Service) handleListing(w http.ResponseWriter, r *http.Request) error {
	if err := s.d.Limit(r.Context(), "details", 60); err != nil {
		return err
	}
	if err := s.d.Guard(r.Context(), "details"); err != nil {
		return err
	}
	v, err := s.View(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		return err
	}
	// Free-preview answers are the same for everyone and may be micro-cached
	// at the edge; anything with locked data is never cached (SEC-15).
	if _, signedIn := auth.From(r.Context()); !signedIn && v["access"] == "preview" {
		httpx.Public(w, time.Second)
	}
	return httpx.OK(w, v)
}

func (s *Service) handleReveal(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	out, err := s.RevealNumber(r.Context(), p, chi.URLParam(r, "id"))
	if err != nil {
		return err
	}
	return httpx.OK(w, out)
}

func (s *Service) handleTag(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	key, err := httpx.IdempotencyKey(r)
	if err != nil {
		return err
	}
	var in TagRequest
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	t, err := s.CreateTag(r.Context(), p, chi.URLParam(r, "id"), key, in)
	if err != nil {
		return err
	}
	return httpx.OK(w, t)
}

func (s *Service) handleWithdraw(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	if err := s.WithdrawTag(r.Context(), p, chi.URLParam(r, "id")); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleReview(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Stars int    `json:"stars"`
		Text  string `json:"text"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	rv, err := s.SaveReview(r.Context(), p, chi.URLParam(r, "id"), in.Stars, in.Text)
	if err != nil {
		return err
	}
	return httpx.OK(w, rv)
}

func (s *Service) handleDeleteReview(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	if err := s.DeleteReview(r.Context(), p, chi.URLParam(r, "id")); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleReply(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.RequireRole(r.Context(), "owner", "broker", "tenant")
	if err != nil {
		return err
	}
	var in struct {
		Text string `json:"text"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	rv, err := s.Reply(r.Context(), p, chi.URLParam(r, "id"), in.Text)
	if err != nil {
		return err
	}
	return httpx.OK(w, rv)
}

func (s *Service) handleReport(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Target   string `json:"target"`
		TargetID string `json:"targetId"`
		Reason   string `json:"reason"`
		Note     string `json:"note"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.Report(r.Context(), p, in.Target, in.TargetID, in.Reason, in.Note); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleFavourites(w http.ResponseWriter, r *http.Request) error {
	p, err := s.requireTenant(r.Context())
	if err != nil {
		return err
	}
	list, err := s.favouriteIDs(r.Context(), p.UserID)
	if err != nil {
		return err
	}
	if r.URL.Query().Get("view") == "ids" {
		return httpx.OK(w, map[string]any{"ids": list})
	}
	items, err := s.previews(r.Context(), list)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) favouriteBody(r *http.Request) (string, error) {
	var in struct {
		ListingID string `json:"listingId"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return "", err
	}
	return in.ListingID, nil
}

func (s *Service) handleAddFavourite(w http.ResponseWriter, r *http.Request) error {
	p, err := s.requireTenant(r.Context())
	if err != nil {
		return err
	}
	id, err := s.favouriteBody(r)
	if err != nil {
		return err
	}
	if err := s.SetFavourite(r.Context(), p, id, true); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleRemoveFavourite(w http.ResponseWriter, r *http.Request) error {
	p, err := s.requireTenant(r.Context())
	if err != nil {
		return err
	}
	id, err := s.favouriteBody(r)
	if err != nil {
		return err
	}
	if err := s.SetFavourite(r.Context(), p, id, false); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleCompare(w http.ResponseWriter, r *http.Request) error {
	p, err := s.requireTenant(r.Context())
	if err != nil {
		return err
	}
	// Compare shows full details: it is limited and counted like the
	// details page, or it would be the way around those limits.
	if err := s.d.Limit(r.Context(), "compare", 20); err != nil {
		return err
	}
	if err := s.d.Guard(r.Context(), "details"); err != nil {
		return err
	}
	var list []string
	for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
		if id = strings.TrimSpace(id); id != "" && !contains(list, id) {
			list = append(list, id)
		}
	}
	items, err := s.Compare(r.Context(), p, list)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleRecentlyViewed(w http.ResponseWriter, r *http.Request) error {
	p, err := s.requireTenant(r.Context())
	if err != nil {
		return err
	}
	items, err := s.RecentlyViewed(r.Context(), p)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleTagged(w http.ResponseWriter, r *http.Request) error {
	p, err := s.requireTenant(r.Context())
	if err != nil {
		return err
	}
	items, err := s.Tagged(r.Context(), p)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleOverview(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	out, err := s.Overview(r.Context(), p)
	if err != nil {
		return err
	}
	return httpx.OK(w, out)
}

func (s *Service) handleAnalytics(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	days, err := strconv.Atoi(r.URL.Query().Get("days"))
	if err != nil {
		return apperr.Field("days", "Choose a number of days.")
	}
	out, err := s.Analytics(r.Context(), p, days, r.URL.Query().Get("listingId"))
	if err != nil {
		return err
	}
	return httpx.OK(w, out)
}

func (s *Service) handlePublisherReviews(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	items, err := s.PublisherReviews(r.Context(), p)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleLeads(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	items, err := s.leads(r.Context(), s.d.Pool, p.UserID, "")
	if err != nil {
		return err
	}
	// Lead lists carry tenant numbers: never cached anywhere.
	w.Header().Set("Cache-Control", "no-store")
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleUpdateLead(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var raw map[string]any
	if err := httpx.Decode(r, &raw, 0); err != nil {
		return err
	}
	var status, notes *string
	var visit *time.Time
	clear := false
	if v, ok := raw["status"].(string); ok {
		status = &v
	}
	if v, ok := raw["notes"].(string); ok {
		notes = &v
	}
	if v, present := raw["visitAt"]; present {
		switch t := v.(type) {
		case nil:
			clear = true
		case string:
			at, err := time.Parse(time.RFC3339Nano, t)
			if err != nil {
				return apperr.Field("visitAt", "Invalid date and time.")
			}
			visit = &at
		default:
			return apperr.Field("visitAt", "Invalid date and time.")
		}
	}
	ld, err := s.UpdateLead(r.Context(), p, chi.URLParam(r, "id"), status, visit, clear, notes)
	if err != nil {
		return err
	}
	return httpx.OK(w, ld)
}
