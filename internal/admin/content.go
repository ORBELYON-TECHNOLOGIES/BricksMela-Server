package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/text"
)

func (h *Handlers) handlePassword(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		CurrentPassword string `json:"currentPassword"`
		NewPassword     string `json:"newPassword"`
		TOTP            string `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := h.d.LimitPeriod(r.Context(), "staff:password", 5, time.Minute); err != nil {
		return err
	}
	if err := h.ChangePassword(r.Context(), in.CurrentPassword, in.NewPassword, in.TOTP); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// Provider product IDs: letters, digits, dot, dash and underscore.
var providerID = regexp.MustCompile(`^[A-Za-z0-9._-]{0,100}$`)

// handleProviders sets a plan's Google Play product ID and Razorpay plan ID
// (needed for Play checkout and Razorpay auto-renew).
func (h *Handlers) handleProviders(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		PlayProductID  string `json:"playProductId"`
		RazorpayPlanID string `json:"razorpayPlanId"`
		TOTP           string `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	in.PlayProductID, in.RazorpayPlanID = strings.TrimSpace(in.PlayProductID), strings.TrimSpace(in.RazorpayPlanID)
	if !providerID.MatchString(in.PlayProductID) || !providerID.MatchString(in.RazorpayPlanID) {
		return apperr.Field("playProductId", "Use letters, digits, dots, dashes or underscores.")
	}
	code := chi.URLParam(r, "code")
	err := h.writeConfirmed(r.Context(), "prices", "edit", in.TOTP, func(tx pgx.Tx, st *Staff) error {
		var oldPlay, oldRzp string
		err := tx.QueryRow(r.Context(), `SELECT play_product_id, razorpay_plan_id FROM billing.plans WHERE code = $1 FOR UPDATE`, code).
			Scan(&oldPlay, &oldRzp)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.NotFound)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `UPDATE billing.plans SET play_product_id = $2, razorpay_plan_id = $3 WHERE code = $1`,
			code, in.PlayProductID, in.RazorpayPlanID); err != nil {
			return err
		}
		// A new Play product has not been priced in the Play Console yet.
		if in.PlayProductID != oldPlay {
			if _, err := tx.Exec(r.Context(), `UPDATE billing.prices SET play_synced = false WHERE plan_code = $1`, code); err != nil {
				return err
			}
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "plan.providers", "plan:"+code, "",
			map[string]string{"playProductId": oldPlay, "razorpayPlanId": oldRzp},
			map[string]string{"playProductId": in.PlayProductID, "razorpayPlanId": in.RazorpayPlanID})
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// handlePlaySynced records that the matching Google Play product now has the
// current price (set in the Play Console), so the screen shows they match.
func (h *Handlers) handlePlaySynced(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		TOTP string `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	code := chi.URLParam(r, "code")
	err := h.writeConfirmed(r.Context(), "prices", "edit", in.TOTP, func(tx pgx.Tx, st *Staff) error {
		tag, err := tx.Exec(r.Context(), `UPDATE billing.prices SET play_synced = true WHERE plan_code = $1
			AND version = (SELECT max(version) FROM billing.prices WHERE plan_code = $1)`, code)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.New(apperr.NotFound)
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "plan.playSynced", "plan:"+code, "", nil, nil)
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// handleLegalList is the current version of each legal document.
func (h *Handlers) handleLegalList(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "content", "view"); err != nil {
		return err
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT DISTINCT ON (type) type, version, title, sections, material, published_at
		FROM content.legal_documents ORDER BY type, version DESC`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var typ, title string
		var version int
		var sections []byte
		var material bool
		var at time.Time
		if err := rows.Scan(&typ, &version, &title, &sections, &material, &at); err != nil {
			return err
		}
		items = append(items, map[string]any{"type": typ, "version": version, "title": title, "sections": json.RawMessage(sections),
			"material": material, "publishedAt": at})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (h *Handlers) handleWordListGet(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "content", "view"); err != nil {
		return err
	}
	kind := chi.URLParam(r, "kind")
	if kind != "blocked" && kind != "abusive" {
		return apperr.New(apperr.NotFound)
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT phrase FROM content.word_lists WHERE kind = $1 ORDER BY lower(phrase)`, kind)
	if err != nil {
		return err
	}
	defer rows.Close()
	phrases := []string{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return err
		}
		phrases = append(phrases, p)
	}
	return httpx.OK(w, map[string]any{"phrases": phrases})
}

// ticketCategoryCode: a short identifier such as reportFollowUp.
var ticketCategoryCode = regexp.MustCompile(`^[a-z][A-Za-z0-9]{0,39}$`)

// maxTicketCategories keeps the app's category chips to one screen.
const maxTicketCategories = 30

// handleTicketCategoriesGet lists every ticket category, inactive included.
func (h *Handlers) handleTicketCategoriesGet(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "content", "view"); err != nil {
		return err
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT code, label, active FROM content.ticket_categories ORDER BY position, code`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var code, label string
		var active bool
		if err := rows.Scan(&code, &label, &active); err != nil {
			return err
		}
		items = append(items, map[string]any{"code": code, "label": label, "active": active})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

type ticketCategory struct {
	Code   string `json:"code"`
	Label  string `json:"label"`
	Active bool   `json:"active"`
}

// checkTicketCategories validates the list as saved: codes are identifiers,
// labels 1 to 60 characters, no code twice, and 'other' stays active because
// emailed tickets use it.
func checkTicketCategories(items []ticketCategory) error {
	if len(items) == 0 || len(items) > maxTicketCategories {
		return apperr.Field("items", "Save 1 to 30 categories.")
	}
	seen := map[string]bool{}
	for i := range items {
		it := &items[i]
		it.Label = text.CollapseSpaces(text.Clean(it.Label))
		if !ticketCategoryCode.MatchString(it.Code) || it.Label == "" || text.Len(it.Label) > 60 || seen[strings.ToLower(it.Code)] {
			return apperr.Field("items", "Every category needs its own code (letters and digits) and a label of up to 60 characters.")
		}
		seen[strings.ToLower(it.Code)] = true
		if it.Code == "other" && !it.Active {
			return apperr.Field("items", "The Other category cannot be switched off: emailed tickets use it.")
		}
	}
	return nil
}

// handleTicketCategories saves the list in its order; categories left out
// are kept as they are (tickets refer to them).
func (h *Handlers) handleTicketCategories(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Items []ticketCategory `json:"items"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := checkTicketCategories(in.Items); err != nil {
		return err
	}
	err := h.write(r.Context(), "content", "edit", func(tx pgx.Tx, st *Staff) error {
		for i, it := range in.Items {
			if _, err := tx.Exec(r.Context(), `INSERT INTO content.ticket_categories (code, label, position, active) VALUES ($1, $2, $3, $4)
				ON CONFLICT (code) DO UPDATE SET label = excluded.label, position = excluded.position, active = excluded.active`,
				it.Code, it.Label, i, it.Active); err != nil {
				return err
			}
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "ticketCategories.set", "ticketCategories", "", nil, in.Items)
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) handleReasonCodesGet(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "content", "view"); err != nil {
		return err
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT code, label, decision, active FROM content.reason_codes ORDER BY position, code`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var code, label, decision string
		var active bool
		if err := rows.Scan(&code, &label, &decision, &active); err != nil {
			return err
		}
		items = append(items, map[string]any{"code": code, "label": label, "decision": decision, "active": active})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

// handleLocalities searches curated localities with their aliases.
func (h *Handlers) handleLocalities(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "content", "view"); err != nil {
		return err
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	if text.Len(q) > 80 {
		return apperr.Field("q", "Too long.")
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT l.id::text, l.name, c.name, c.state, l.district, l.pincodes,
			ST_Y(l.centre::geometry), ST_X(l.centre::geometry),
			coalesce((SELECT jsonb_agg(jsonb_build_object('alias', a.alias, 'kind', a.kind) ORDER BY a.alias)
				FROM catalog.locality_aliases a WHERE a.locality_id = l.id), '[]')
		FROM catalog.localities l JOIN catalog.cities c ON c.id = l.city_id
		WHERE $1 = '' OR lower(l.name) LIKE '%' || $1 || '%' OR lower(c.name) LIKE '%' || $1 || '%' OR $1 = ANY (l.pincodes)
		ORDER BY c.name, l.name LIMIT 100`, strings.NewReplacer(`%`, `\%`, `_`, `\_`).Replace(q))
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, city, state, district string
		var pins []string
		var lat, lng float64
		var aliases []byte
		if err := rows.Scan(&id, &name, &city, &state, &district, &pins, &lat, &lng, &aliases); err != nil {
			return err
		}
		items = append(items, map[string]any{"id": id, "name": name, "city": city, "state": state, "district": district,
			"pincodes": pins, "lat": lat, "lng": lng, "aliases": json.RawMessage(aliases)})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

// handlePlaceRequests lists nearby places typed by publishers, most used
// first, for staff to add as localities or landmarks (LIST-10).
func (h *Handlers) handlePlaceRequests(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "content", "view"); err != nil {
		return err
	}
	status := r.URL.Query().Get("status")
	if status == "" {
		status = "open"
	}
	if status != "open" && status != "added" && status != "dismissed" {
		return apperr.Field("status", "Unknown status.")
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT p.id::text, p.name, p.pincode, p.city, p.category, p.status, p.updated_at,
			(SELECT count(*) FROM catalog.place_request_listings x WHERE x.request_id = p.id)
		FROM catalog.place_requests p WHERE p.status = $1
		ORDER BY 8 DESC, p.updated_at DESC LIMIT 200`, status)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, pin, city, category, st string
		var at time.Time
		var listings int
		if err := rows.Scan(&id, &name, &pin, &city, &category, &st, &at, &listings); err != nil {
			return err
		}
		items = append(items, map[string]any{"id": id, "name": name, "pincode": pin, "city": city, "category": category,
			"status": st, "updatedAt": at, "listings": listings})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

// handleDecidePlaceRequest marks a typed place as added (staff curated it)
// or dismissed.
func (h *Handlers) handleDecidePlaceRequest(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Status string `json:"status"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if in.Status != "added" && in.Status != "dismissed" {
		return apperr.Field("status", "Choose added or dismissed.")
	}
	id := chi.URLParam(r, "id")
	if !ids.Valid(id) {
		return apperr.New(apperr.NotFound)
	}
	err := h.write(r.Context(), "content", "edit", func(tx pgx.Tx, st *Staff) error {
		var name string
		err := tx.QueryRow(r.Context(), `UPDATE catalog.place_requests SET status = $2, decided_by = $3, decided_at = $4, updated_at = $4
			WHERE id = $1 RETURNING name`, id, in.Status, st.ID, h.d.Now()).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.NotFound)
		}
		if err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "content.placeRequest", "place:"+name, in.Status, nil, nil)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
