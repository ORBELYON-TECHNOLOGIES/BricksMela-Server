package admin

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/search"
)

// Reports queue (REPORT-01), review moderation (REVIEW-02), zero-result
// places (SEARCH-17) and scraping flags (ACCESS-04).

func (h *Handlers) mountReports(r chi.Router) {
	r.Get("/reports", httpx.H(h.handleReports))
	r.Post("/reports/{target}/{id}/decision", httpx.H(h.handleReportDecision))
	r.Get("/reviews", httpx.H(h.handleStaffReviews))
	r.Post("/reviews/{id}/visibility", httpx.H(h.handleReviewVisibility))
	r.Get("/search/zero-results", httpx.H(h.handleZeroResults))
	r.Get("/security/flags", httpx.H(h.handleAbuseFlags))
}

func (h *Handlers) handleReports(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "moderation", "view"); err != nil {
		return err
	}
	items, err := h.eng.OpenReports(r.Context())
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

// handleReportDecision: action taken (a listing is rejected with a reason
// code, through the moderation decision; a review stays hidden) or
// dismissed (the item is shown again). Every reporter is told the outcome.
func (h *Handlers) handleReportDecision(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Decision   string `json:"decision"`
		ReasonCode string `json:"reasonCode"`
		Message    string `json:"message"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	target, id := chi.URLParam(r, "target"), chi.URLParam(r, "id")
	var changes *search.Changes
	err := h.write(r.Context(), "moderation", "approve", "-", func(tx pgx.Tx, st *Staff) error {
		reject := func(listingID string) error {
			return h.mod.Decide(r.Context(), tx, st.ID, listingID, "reject", in.ReasonCode, in.Message, nil)
		}
		var err error
		changes, err = h.eng.DecideReport(r.Context(), tx, st.ID, target, id, in.Decision, reject)
		if err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "report."+in.Decision, target+":"+id, in.Message, nil, in)
	})
	if err != nil {
		return err
	}
	changes.Publish(r.Context(), h.d.KV)
	return httpx.NoContent(w)
}

func (h *Handlers) handleStaffReviews(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "moderation", "view"); err != nil {
		return err
	}
	items, err := h.eng.StaffReviews(r.Context(), r.URL.Query().Get("status"), r.URL.Query().Get("q"))
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

// handleReviewVisibility hides or shows a review and/or its reply, with a
// reason in the audit log.
func (h *Handlers) handleReviewVisibility(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Review *string `json:"review"`
		Reply  *string `json:"reply"`
		Reason string  `json:"reason"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	id := chi.URLParam(r, "id")
	var changes *search.Changes
	err := h.write(r.Context(), "moderation", "approve", "-", func(tx pgx.Tx, st *Staff) error {
		var err error
		if changes, err = h.eng.SetReviewVisibility(r.Context(), tx, id, in.Review, in.Reply); err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "review.visibility", "review:"+id, in.Reason, nil, in)
	})
	if err != nil {
		return err
	}
	changes.Publish(r.Context(), h.d.KV)
	return httpx.NoContent(w)
}

func (h *Handlers) handleZeroResults(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "dashboard", "view"); err != nil {
		return err
	}
	days := 7
	if s := r.URL.Query().Get("days"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			return apperr.Field("days", "Choose 1 to 90 days.")
		}
		days = n
	}
	items, err := h.srch.ZeroResults(r.Context(), days)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items, "days": days})
}

// abuseFlag is one subject blocked for scraping. Devices and networks are
// keyed hashes; accounts are named so staff can act on them.
type abuseFlag struct {
	Kind     string    `json:"kind"` // account, device, network
	UserID   *string   `json:"userId"`
	UserName *string   `json:"userName"`
	Email    *string   `json:"email"`
	Endpoint string    `json:"endpoint"`
	Blocks   int       `json:"blocks"`
	FirstAt  time.Time `json:"firstAt"`
	LastAt   time.Time `json:"lastAt"`
}

func (h *Handlers) handleAbuseFlags(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "users", "view"); err != nil {
		return err
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT f.kind, f.user_id::text, u.full_name, u.email, f.endpoint, f.blocks, f.first_at, f.last_at
		FROM admin.abuse_flags f LEFT JOIN identity.users u ON u.id = f.user_id
		WHERE f.last_at > $1 ORDER BY f.last_at DESC LIMIT 200`, h.d.Now().AddDate(0, 0, -30))
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []abuseFlag{}
	for rows.Next() {
		var f abuseFlag
		if err := rows.Scan(&f.Kind, &f.UserID, &f.UserName, &f.Email, &f.Endpoint, &f.Blocks, &f.FirstAt, &f.LastAt); err != nil {
			return err
		}
		items = append(items, f)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}
