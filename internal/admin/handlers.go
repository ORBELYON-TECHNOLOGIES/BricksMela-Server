package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-pdf/fpdf"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"bricksmela/backend/internal/billing"
	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/engagement"
	"bricksmela/backend/internal/identity"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/moderation"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/providers/messaging"
	"bricksmela/backend/internal/search"
	"bricksmela/backend/internal/support"
)

// Handlers is the staff API.
type Handlers struct {
	Service
	ids      *identity.Service
	listings *listing.Service
	mod      *moderation.Service
	billing  *billing.Service
	support  *support.Service
	eng      *engagement.Service
	srch     *search.Service

	// Requests and 5xx answers on this instance, for the dashboard.
	Requests, Failures *atomic.Int64
}

// New builds the staff API on the modules it manages.
func New(d *core.Deps, ident *identity.Service, listings *listing.Service, mod *moderation.Service, bill *billing.Service,
	sup *support.Service, eng *engagement.Service, srch *search.Service) *Handlers {
	return &Handlers{Service: Service{d: d}, ids: ident, listings: listings, mod: mod, billing: bill, support: sup, eng: eng,
		srch: srch, Requests: &atomic.Int64{}, Failures: &atomic.Int64{}}
}

// signedIn refuses a request without a staff session before anything of it
// is read: its body is not parsed, and the answer says nothing about the
// route (whether a setting exists, what a form expects). Each handler then
// checks the staff member's permission for what is asked.
func signedIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := auth.Require(r.Context()); err != nil {
			httpx.WriteError(w, r, err)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// may refuses, before anything of the request is read, a staff member who
// holds none of the given permissions of feature: they are told 403 whatever
// they sent, not what the form expects or whether the thing exists. A route
// has it when its handler has to read the request before it reaches its own
// permission check. Where the permission depends on what is asked (creating
// or editing, the kind of sanction) every permission the route can need is
// listed here, and the handler checks the exact one as soon as it has parsed
// the request, before it validates it.
func (h *Handlers) may(feature string, actions ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := h.requireAny(r.Context(), feature, actions...); err != nil {
				httpx.WriteError(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// createOrEdit is the content permission a save needs: "create" without an
// id, "edit" with one.
func createOrEdit(id string) string {
	if id == "" {
		return "create"
	}
	return "edit"
}

// Mount registers /admin/v1.
func (h *Handlers) Mount(r chi.Router) {
	// Signing in is all a caller without a staff session may do.
	r.Post("/auth/login", httpx.H(h.handleLogin))
	r.Post("/auth/totp", httpx.H(h.handleTOTP))
	r.Post("/auth/refresh", httpx.H(h.handleRefresh))
	r = r.With(signedIn)
	r.Post("/auth/logout", httpx.H(h.handleLogout))
	r.Get("/me", httpx.H(h.handleMe))
	r.Post("/me/password", httpx.H(h.handlePassword))
	r.Get("/dashboard", httpx.H(h.handleDashboard))
	r.Get("/costs", httpx.H(h.handleCosts))
	r.With(h.may("settings", "edit")).Put("/costs/{month}/{item}", httpx.H(h.handleSaveCost))

	r.Get("/moderation/queue", httpx.H(h.handleQueue))
	r.Get("/moderation/queue/{id}", httpx.H(h.handleCase))
	r.Post("/moderation/queue/{id}/decision", httpx.H(h.handleDecision))
	r.Post("/moderation/queue/{id}/declaration-pdf", httpx.H(h.handleDeclarationPDF))
	r.Post("/moderation/listings/{id}/duplicate", httpx.H(h.handleConfirmDuplicate))
	r.Post("/moderation/listings/{id}/separate", httpx.H(h.handleSeparate))
	h.mountReports(r)

	r.Get("/users", httpx.H(h.handleUsers))
	r.With(h.may("users", "edit", "delete")).Post("/users/{id}/sanction", httpx.H(h.handleSanction))
	r.Post("/users/{id}/reset-sessions", httpx.H(h.handleResetSessions))
	r.Post("/users/{id}/data-export", httpx.H(h.handleUserExport))

	r.Get("/tickets", httpx.H(h.handleTickets))
	r.Post("/tickets/{id}/messages", httpx.H(h.handleTicketReply))

	r.Get("/refunds", httpx.H(h.handleRefunds))
	r.Post("/refunds/{id}/approve", httpx.H(h.handleApproveRefund))
	r.Get("/payments/reconciliation", httpx.H(h.handleReconciliation))

	r.Get("/prices", httpx.H(h.handlePrices))
	r.Post("/prices/{code}", httpx.H(h.handleSetPrice))
	r.Post("/prices/{code}/providers", httpx.H(h.handleProviders))
	r.Post("/prices/{code}/play-synced", httpx.H(h.handlePlaySynced))
	r.Get("/promo", httpx.H(h.handlePromos))
	r.With(h.may("promoCodes", "create")).Post("/promo", httpx.H(h.handleSavePromo))
	r.Patch("/promo/{code}", httpx.H(h.handlePausePromo))

	r.Get("/settings", httpx.H(h.handleSettings))
	r.With(h.may("settings", "edit")).Patch("/settings/{key}", httpx.H(h.handleSetSetting))

	r.Get("/staff", httpx.H(h.handleStaffList))
	r.Post("/staff", httpx.H(h.handleSaveStaff))
	r.Get("/audit", httpx.H(h.handleAudit))

	r.Get("/content/faq", httpx.H(h.handleFAQList))
	r.With(h.may("content", "create", "edit")).Post("/content/faq", httpx.H(h.handleSaveFAQ))
	r.Delete("/content/faq/{id}", httpx.H(h.handleDeleteFAQ))
	r.Get("/content/legal", httpx.H(h.handleLegalList))
	r.With(h.may("content", "approve")).Post("/content/legal", httpx.H(h.handlePublishLegal))
	r.Get("/content/word-lists/{kind}", httpx.H(h.handleWordListGet))
	r.With(h.may("content", "edit")).Post("/content/word-lists/{kind}", httpx.H(h.handleWordList))
	r.Get("/content/reason-codes", httpx.H(h.handleReasonCodesGet))
	r.Post("/content/reason-codes", httpx.H(h.handleReasonCodes))
	r.Get("/content/ticket-categories", httpx.H(h.handleTicketCategoriesGet))
	r.With(h.may("content", "edit")).Post("/content/ticket-categories", httpx.H(h.handleTicketCategories))
	r.Get("/content/localities", httpx.H(h.handleLocalities))
	r.With(h.may("content", "create", "edit")).Post("/content/localities", httpx.H(h.handleSaveLocality))
	r.Get("/content/place-requests", httpx.H(h.handlePlaceRequests))
	r.With(h.may("content", "edit")).Post("/content/place-requests/{id}", httpx.H(h.handleDecidePlaceRequest))
}

// Auth

func (h *Handlers) handleLogin(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	c, err := h.SignIn(r.Context(), in.Email, in.Password)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]string{"challenge": c})
}

func (h *Handlers) handleTOTP(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Challenge string `json:"challenge"`
		Code      string `json:"code"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := h.d.LimitPeriod(r.Context(), "staff:totp", 20, time.Minute); err != nil {
		return err
	}
	t, err := h.VerifyTOTP(r.Context(), in.Challenge, in.Code)
	if err != nil {
		return err
	}
	return httpx.OK(w, t)
}

func (h *Handlers) handleRefresh(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		RefreshToken string `json:"refreshToken"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	t, err := h.Refresh(r.Context(), in.RefreshToken)
	if err != nil {
		return err
	}
	return httpx.OK(w, t)
}

func (h *Handlers) handleLogout(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	if err := db.Tx(r.Context(), h.d.Pool, func(tx pgx.Tx) error { return h.revoke(r.Context(), tx, p.SessionID) }); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) handleMe(w http.ResponseWriter, r *http.Request) error {
	st, err := h.staffFor(r.Context())
	if err != nil {
		return err
	}
	return httpx.OK(w, st)
}

// write runs a staff write in a transaction with its audit entry.
func (h *Handlers) write(ctx context.Context, feature, action string, fn func(tx pgx.Tx, st *Staff) error) error {
	return h.staffWrite(ctx, feature, action, nil, fn)
}

// writeConfirmed is write for a sensitive change: it goes through only with
// a fresh TOTP code from the staff member's authenticator.
func (h *Handlers) writeConfirmed(ctx context.Context, feature, action, totp string, fn func(tx pgx.Tx, st *Staff) error) error {
	return h.staffWrite(ctx, feature, action, &totp, fn)
}

// staffWrite checks the permission, then the TOTP code when the caller asks
// for one, and runs the write. Whether a code is needed is decided by the
// handler alone (totp is nil or not): nothing the client sends can stand
// for "no code needed".
func (h *Handlers) staffWrite(ctx context.Context, feature, action string, totp *string, fn func(tx pgx.Tx, st *Staff) error) error {
	st, err := h.require(ctx, feature, action)
	if err != nil {
		return err
	}
	if totp == nil {
		return db.Tx(ctx, h.d.Pool, func(tx pgx.Tx) error { return fn(tx, st) })
	}
	// The code is what stands between a stolen session and a sensitive
	// change, so it cannot be tried without end: wrong codes count towards
	// the lock that sign-in uses.
	if wait, err := h.d.KV.Locked(ctx, totpLockKey+st.ID); err != nil {
		return err
	} else if wait > 0 {
		return apperr.Retry(apperr.RateLimited, wait)
	}
	// Counted before the code is checked (kv.Guess), so codes sent together
	// cannot outrun the limit.
	n, ok, err := h.d.KV.Guess(ctx, totpLockKey+st.ID, totpLockAfter, totpLockWindow)
	if err != nil {
		return err
	}
	if !ok {
		return apperr.Retry(apperr.RateLimited, totpLockWindow)
	}
	wrong := false
	err = db.Tx(ctx, h.d.Pool, func(tx pgx.Tx) error {
		if err := h.confirmTOTP(ctx, tx, st.ID, *totp); err != nil {
			wrong = apperr.Is(err, apperr.InvalidCode)
			return err
		}
		wrong = false
		return fn(tx, st)
	})
	switch {
	case wrong:
		h.wrongConfirmation(ctx, st.ID, n)
	case err == nil:
		_ = h.d.KV.ClearFailures(ctx, totpLockKey+st.ID)
	default:
		// The code was right or could not be checked, and the change
		// failed for another reason: not a wrong code.
		_ = h.d.KV.Forgive(context.WithoutCancel(ctx), totpLockKey+st.ID)
	}
	return err
}

// Dashboard

func (h *Handlers) handleDashboard(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "dashboard", "view"); err != nil {
		return err
	}
	ctx := r.Context()
	now := h.d.Now()
	counts := func(q string, args ...any) (map[string]int, error) {
		rows, err := h.d.Pool.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]int{}
		for rows.Next() {
			var k string
			var v int64
			if err := rows.Scan(&k, &v); err != nil {
				return nil, err
			}
			out[k] = int(v)
		}
		return out, rows.Err()
	}
	users, err := counts(`SELECT role, count(*) FROM identity.users WHERE created_at > $1 AND status <> 'deleted' GROUP BY role`, now.AddDate(0, 0, -7))
	if err != nil {
		return err
	}
	listings, err := counts(`SELECT status, count(*) FROM listing.listings WHERE status <> 'deleted' GROUP BY status`)
	if err != nil {
		return err
	}
	revenue, err := counts(`SELECT plan_code, sum(total_paise) FROM billing.orders WHERE state = 'success' AND created_at > $1 GROUP BY plan_code`, now.AddDate(0, 0, -30))
	if err != nil {
		return err
	}
	cities, err := counts(`SELECT city, count(*) FROM search.listing_search GROUP BY city ORDER BY count(*) DESC LIMIT 5`)
	if err != nil {
		return err
	}
	var queue, oldest, subs, tags, refunds int
	if err := h.d.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM moderation.queue),
			coalesce((SELECT extract(epoch FROM ($1 - min(submitted_at))) / 3600 FROM moderation.queue), 0)::int,
			(SELECT count(*) FROM billing.entitlements WHERE status = 'active' AND ends_at > $1),
			(SELECT count(*) FROM engagement.leads WHERE created_at >= $2),
			(SELECT count(*) FROM billing.refunds WHERE status IN ('due', 'failed'))`, now, ist.Date(now)).Scan(&queue, &oldest, &subs, &tags, &refunds); err != nil {
		return err
	}
	rate := 0.0
	if n := h.Requests.Load(); n > 0 {
		rate = float64(h.Failures.Load()) * 100 / float64(n)
	}
	return httpx.OK(w, map[string]any{"newUsersByRole": users, "listingsByStatus": listings, "revenuePaiseByPlan": revenue,
		"topCities": cities, "queueSize": queue, "oldestQueueHours": oldest, "activeSubscriptions": subs, "tagsToday": tags,
		"refundsPending": refunds, "errorRatePercent": float64(int(rate*100)) / 100})
}

// Moderation

type queueItem struct {
	ID            string    `json:"id"`
	ListingName   string    `json:"listingName"`
	Category      string    `json:"category"`
	PublisherName string    `json:"publisherName"`
	PublisherRole string    `json:"publisherRole"`
	City          string    `json:"city"`
	SubmittedAt   time.Time `json:"submittedAt"`
	Flags         []string  `json:"flags"`
}

const queueSelect = `SELECT q.listing_id::text, l.name, coalesce(l.category, ''), u.full_name, l.publisher_role,
	coalesce(nullif(l.city, ''), l.content->'address'->>'city', ''), q.submitted_at, q.flags
	FROM moderation.queue q JOIN listing.listings l ON l.id = q.listing_id JOIN identity.users u ON u.id = l.publisher_id`

func scanQueue(row pgx.Row) (queueItem, error) {
	var it queueItem
	err := row.Scan(&it.ID, &it.ListingName, &it.Category, &it.PublisherName, &it.PublisherRole, &it.City, &it.SubmittedAt, &it.Flags)
	return it, err
}

func (h *Handlers) handleQueue(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "moderation", "view"); err != nil {
		return err
	}
	// Flagged first, then oldest first (section 6.6).
	rows, err := h.d.Pool.Query(r.Context(), queueSelect+` ORDER BY (cardinality(q.flags) > 0) DESC, q.submitted_at LIMIT 500`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []queueItem{}
	for rows.Next() {
		it, err := scanQueue(rows)
		if err != nil {
			return err
		}
		items = append(items, it)
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (h *Handlers) handleCase(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "moderation", "view"); err != nil {
		return err
	}
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	if !ids.Valid(id) {
		return apperr.New(apperr.NotFound)
	}
	item, err := scanQueue(h.d.Pool.QueryRow(ctx, queueSelect+` WHERE q.listing_id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.New(apperr.NotFound)
	}
	if err != nil {
		return err
	}
	l, err := h.listings.Get(ctx, h.d.Pool, id)
	if err != nil {
		return err
	}
	content := l.Content
	content.Photos = append([]domain.Photo(nil), l.Content.Photos...)
	if err := h.listings.SignPhotos(ctx, h.d.Pool, l.ID, content.Photos); err != nil {
		return err
	}
	flags := map[string]string{}
	rows, err := h.d.Pool.Query(ctx, `SELECT id::text, coalesce(flag_reason, safety_status) FROM media.photos
		WHERE listing_id = $1 AND (safety_status = 'flagged' OR state = 'rejected' OR safety_status = 'pending')`, id)
	if err != nil {
		return err
	}
	for rows.Next() {
		var pid, reason string
		if err := rows.Scan(&pid, &reason); err != nil {
			rows.Close()
			return err
		}
		if reason == "pending" {
			reason = "Not checked by the safety model"
		}
		flags[pid] = reason
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	codes := []map[string]string{}
	rows, err = h.d.Pool.Query(ctx, `SELECT code, label, decision FROM content.reason_codes WHERE active ORDER BY position`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var c, lbl, d string
		if err := rows.Scan(&c, &lbl, &d); err != nil {
			rows.Close()
			return err
		}
		codes = append(codes, map[string]string{"code": c, "label": lbl, "decision": d})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	var live, rejected, reports int
	if err := h.d.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status IN ('live', 'liveNotConfirmed')),
			count(*) FILTER (WHERE status = 'rejected'),
			(SELECT count(*) FROM engagement.reports rp JOIN listing.listings x ON x.id = rp.target_id WHERE x.publisher_id = $1)
		FROM listing.listings WHERE publisher_id = $1`, l.PublisherID).Scan(&live, &rejected, &reports); err != nil {
		return err
	}
	dups, err := h.mod.Duplicates(ctx, h.d.Pool, l.ID)
	if err != nil {
		return err
	}
	docs, err := h.caseDocuments(ctx, l.ID)
	if err != nil {
		return err
	}
	decl := map[string]any{}
	var version int
	var typed, sha string
	var signed time.Time
	if err := h.d.Pool.QueryRow(ctx, `SELECT version, typed_name, signed_at, sha256 FROM declaration.signatures WHERE listing_id = $1
		ORDER BY signed_at DESC LIMIT 1`, id).Scan(&version, &typed, &signed, &sha); err == nil {
		decl = map[string]any{"version": version, "typedName": typed, "signedAt": signed, "sha256": sha}
	}
	return httpx.OK(w, map[string]any{"item": item, "content": content, "photoFlags": flags, "reasonCodes": codes,
		"publisherHistory": map[string]int{"live": live, "rejected": rejected, "reports": reports}, "duplicates": dups,
		"documents": docs, "declaration": decl})
}

func (h *Handlers) handleDecision(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Decision   string `json:"decision"`
		ReasonCode string `json:"reasonCode"`
		Message    string `json:"message"`
		TOTP       string `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	// A ban is final wherever it is made from, so this one needs a fresh
	// TOTP code as the ban on the Users screen does.
	action := "approve"
	var totp *string
	if in.Decision == "banPublisher" {
		action, totp = "delete", &in.TOTP
	}
	id := chi.URLParam(r, "id")
	err := h.staffWrite(r.Context(), "moderation", action, totp, func(tx pgx.Tx, st *Staff) error {
		ban := func(ctx context.Context, tx pgx.Tx, userID, reason string) error {
			if !st.Can("users", "delete") {
				return apperr.New(apperr.Forbidden)
			}
			return h.ids.Ban(ctx, tx, userID, reason)
		}
		if err := h.mod.Decide(r.Context(), tx, st.ID, id, in.Decision, in.ReasonCode, in.Message, ban); err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "moderation."+in.Decision, "listing:"+id, in.ReasonCode+" "+in.Message, nil, nil)
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// handleDeclarationPDF renders the signed declaration record as a PDF.
func (h *Handlers) handleDeclarationPDF(w http.ResponseWriter, r *http.Request) error {
	st, err := h.require(r.Context(), "moderation", "view")
	if err != nil {
		return err
	}
	ctx := r.Context()
	id := chi.URLParam(r, "id")
	if !ids.Valid(id) {
		return apperr.New(apperr.NotFound)
	}
	var sigID, role, typed, key, email, phone, ip, device, sha string
	var version int
	var signed time.Time
	err = h.d.Pool.QueryRow(ctx, `SELECT id::text, role, version, typed_name, signature_key, email, phone_masked, ip, device, signed_at, sha256
		FROM declaration.signatures WHERE listing_id = $1 ORDER BY signed_at DESC LIMIT 1`, id).
		Scan(&sigID, &role, &version, &typed, &key, &email, &phone, &ip, &device, &signed, &sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.New(apperr.NotFound)
	}
	if err != nil {
		return err
	}
	var common []string
	var specific string
	if err := h.d.Pool.QueryRow(ctx, `SELECT common, role_specific FROM declaration.texts WHERE role = $1 AND version = $2`, role, version).
		Scan(&common, &specific); err != nil {
		return err
	}
	png, err := h.d.Objects.Get(ctx, h.d.Cfg.R2PrivateBucket, key, 1<<20)
	if err != nil {
		return err
	}
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.AddPage()
	pdf.SetFont("Helvetica", "B", 14)
	pdf.Cell(0, 10, "Property Listing Declaration ("+role+", version "+fmt.Sprint(version)+")")
	pdf.Ln(12)
	pdf.SetFont("Helvetica", "", 10)
	for i, c := range append(common, specific) {
		pdf.MultiCell(0, 5, fmt.Sprintf("%d. %s", i+1, c), "", "", false)
		pdf.Ln(1)
	}
	pdf.Ln(4)
	for _, kv := range [][2]string{{"Typed name", typed}, {"Email", email}, {"Number", phone}, {"Signed (UTC)", signed.UTC().Format(time.RFC3339)},
		{"IP address", ip}, {"Device", device}, {"Record SHA-256", sha}, {"Listing", id}} {
		pdf.CellFormat(40, 6, kv[0], "", 0, "", false, 0, "")
		pdf.CellFormat(0, 6, kv[1], "", 1, "", false, 0, "")
	}
	pdf.RegisterImageOptionsReader("signature", fpdf.ImageOptions{ImageType: "PNG"}, bytes.NewReader(png))
	pdf.ImageOptions("signature", 15, pdf.GetY()+4, 70, 0, false, fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
	var buf bytes.Buffer
	if err := pdf.Output(&buf); err != nil {
		return err
	}
	pdfKey := "declarations/" + sigID + ".pdf"
	if err := h.d.Objects.Put(ctx, h.d.Cfg.R2PrivateBucket, pdfKey, "application/pdf", buf.Bytes()); err != nil {
		return err
	}
	url, err := h.d.Objects.PresignGet(h.d.Cfg.R2PrivateBucket, pdfKey, h.d.Cfg.PhotoURLTTL)
	if err != nil {
		return err
	}
	if err := db.Tx(ctx, h.d.Pool, func(tx pgx.Tx) error {
		return Audit(ctx, tx, h.d.Now(), st.ID, "declaration.viewed", "listing:"+id, "", nil, nil)
	}); err != nil {
		return err
	}
	return httpx.OK(w, map[string]string{"url": url})
}

// Users

func (h *Handlers) handleUsers(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "users", "view"); err != nil {
		return err
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	if text.Len(q) > 100 {
		return apperr.Field("q", "Too long.")
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT u.id::text, u.full_name, u.email, u.role, u.status, u.created_at,
			(SELECT count(*) FROM listing.listings l WHERE l.publisher_id = u.id AND l.status <> 'deleted'),
			u.suspended_until, u.suspension_reason
		FROM identity.users u WHERE u.status <> 'deleted' AND ($1 = '' OR u.email LIKE '%' || $1 || '%' OR lower(u.full_name) LIKE '%' || $1 || '%'
			OR u.id::text = $1)
		ORDER BY u.created_at DESC LIMIT 100`, strings.NewReplacer(`%`, `\%`, `_`, `\_`).Replace(q))
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, email, role, status string
		var created time.Time
		var count int
		var until *time.Time
		var reason *string
		if err := rows.Scan(&id, &name, &email, &role, &status, &created, &count, &until, &reason); err != nil {
			return err
		}
		items = append(items, map[string]any{"id": id, "name": name, "email": email, "role": role, "status": status,
			"createdAt": created, "listingCount": count, "suspendedUntil": until, "reason": reason})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (h *Handlers) handleSanction(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Sanction string `json:"sanction"`
		Reason   string `json:"reason"`
		TOTP     string `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	// A ban is final, so it needs a fresh TOTP code; other sanctions do not.
	action := "edit"
	var totp *string
	if in.Sanction == "ban" {
		action, totp = "delete", &in.TOTP
	}
	if _, err := h.require(r.Context(), "users", action); err != nil {
		return err
	}
	in.Reason = text.Clean(in.Reason)
	if in.Reason == "" || text.Len(in.Reason) > 500 {
		return apperr.Field("reason", "A reason is required.")
	}
	id := chi.URLParam(r, "id")
	if !ids.Valid(id) {
		return apperr.New(apperr.NotFound)
	}
	err := h.staffWrite(r.Context(), "users", action, totp, func(tx pgx.Tx, st *Staff) error {
		ctx := r.Context()
		now := h.d.Now()
		var err error
		switch in.Sanction {
		case "suspend7Days", "suspend30Days", "suspendUntilResolved":
			var until *time.Time
			if in.Sanction != "suspendUntilResolved" {
				days := 7
				if in.Sanction == "suspend30Days" {
					days = 30
				}
				t := ist.PlanEnd(now, days)
				until = &t
			}
			if err = h.ids.Suspend(ctx, tx, id, until, in.Reason); err == nil {
				err = h.listings.SuspendPublisher(ctx, tx, id)
			}
		case "ban":
			err = h.ids.Ban(ctx, tx, id, in.Reason)
		case "reinstate":
			if err = h.ids.Reinstate(ctx, tx, id); err == nil {
				err = h.listings.RestorePublisher(ctx, tx, id)
			}
		default:
			return apperr.Field("sanction", "Unknown sanction.")
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, now, st.ID, "user."+in.Sanction, "user:"+id, in.Reason, nil, nil)
	})
	if err != nil {
		return err
	}
	h.ids.Forget(id)
	return httpx.NoContent(w)
}

func (h *Handlers) handleResetSessions(w http.ResponseWriter, r *http.Request) error {
	id := chi.URLParam(r, "id")
	if !ids.Valid(id) {
		return apperr.New(apperr.NotFound)
	}
	err := h.write(r.Context(), "users", "edit", func(tx pgx.Tx, st *Staff) error {
		if err := h.ids.RevokeAll(r.Context(), tx, id, "", "staffReset"); err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "user.resetSessions", "user:"+id, "", nil, nil)
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) handleUserExport(w http.ResponseWriter, r *http.Request) error {
	st, err := h.require(r.Context(), "users", "edit")
	if err != nil {
		return err
	}
	id := chi.URLParam(r, "id")
	if !ids.Valid(id) {
		return apperr.New(apperr.NotFound)
	}
	if err := h.support.RequestExport(r.Context(), id, "staff:"+st.ID); err != nil {
		return err
	}
	if err := db.Tx(r.Context(), h.d.Pool, func(tx pgx.Tx) error {
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "user.dataExport", "user:"+id, "", nil, nil)
	}); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// Tickets

func (h *Handlers) handleTickets(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "tickets", "view"); err != nil {
		return err
	}
	list, err := support.Load(r.Context(), h.d.Pool, "", "", false)
	if err != nil {
		return err
	}
	items := make([]map[string]any, 0, len(list))
	for _, t := range list {
		items = append(items, map[string]any{"ticket": t, "userName": t.UserName, "source": t.Source})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (h *Handlers) handleTicketReply(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Message string `json:"message"`
		Resolve bool   `json:"resolve"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	id := chi.URLParam(r, "id")
	err := h.write(r.Context(), "tickets", "edit", func(tx pgx.Tx, st *Staff) error {
		if err := h.support.StaffReply(r.Context(), tx, st.ID, id, in.Message, in.Resolve); err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "ticket.reply", "ticket:"+id, "", nil, map[string]bool{"resolve": in.Resolve})
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// Refunds and payments

func (h *Handlers) handleRefunds(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "refunds", "view"); err != nil {
		return err
	}
	items, err := h.billing.Refunds(r.Context())
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (h *Handlers) handleApproveRefund(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		TOTP string `json:"totp"`
	}
	if err := httpx.DecodeOptional(r, &in, 0); err != nil {
		return err
	}
	id := chi.URLParam(r, "id")
	var staffID string
	err := h.writeConfirmed(r.Context(), "refunds", "approve", in.TOTP, func(tx pgx.Tx, st *Staff) error {
		staffID = st.ID
		if err := h.billing.ApproveRefund(r.Context(), tx, st.ID, id); err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "refund.approve", "refund:"+id, "", nil, nil)
	})
	// The gateway did not make the refund. Everything above is rolled back
	// and the refund stays due, so the attempt is written to the audit log
	// on its own: who tried and when is on record, and Finance tries again.
	var notMade *billing.RefundNotMade
	if errors.As(err, &notMade) {
		ctx := context.WithoutCancel(r.Context())
		if e := db.Tx(ctx, h.d.Pool, func(tx pgx.Tx) error {
			return Audit(ctx, tx, h.d.Now(), staffID, "refund.approveFailed", "refund:"+id,
				"The payment gateway did not make the refund. It stays due.", nil, nil)
		}); e != nil {
			slog.ErrorContext(ctx, "failed refund approval not written to the audit log", "refund", id, "err", e)
		}
	}
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) handleReconciliation(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "refunds", "view"); err != nil {
		return err
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT o.id::text, u.full_name, o.plan_code, o.total_paise, o.state, o.updated_at,
			coalesce((SELECT note FROM billing.order_events e WHERE e.order_id = o.id ORDER BY at DESC LIMIT 1), '')
		FROM billing.orders o JOIN identity.users u ON u.id = o.user_id
		WHERE o.state IN ('reconciliationRequired', 'duplicateReview') ORDER BY o.updated_at DESC LIMIT 200`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, plan, state, note string
		var total int64
		var at time.Time
		if err := rows.Scan(&id, &name, &plan, &total, &state, &at, &note); err != nil {
			return err
		}
		items = append(items, map[string]any{"orderId": id, "userName": name, "planCode": plan, "totalPaise": total,
			"state": state, "updatedAt": at, "note": note})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

// Prices and promo codes

func (h *Handlers) handlePrices(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "prices", "view"); err != nil {
		return err
	}
	// Boost plans have no price until the Super Admin sets one, so they are
	// listed with zero and inactive.
	rows, err := h.d.Pool.Query(r.Context(), `SELECT p.code, p.audience, p.days, coalesce(pr.shown_paise, 0), coalesce(pr.price_paise, 0),
			coalesce(pr.version, 0), coalesce(pr.play_synced, false) OR p.play_product_id = '', p.play_product_id, p.razorpay_plan_id, p.active
		FROM billing.plans p LEFT JOIN LATERAL (SELECT * FROM billing.prices WHERE plan_code = p.code ORDER BY version DESC LIMIT 1) pr ON true
		ORDER BY p.audience, p.days`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var code, audience, playID, rzpPlan string
		var days, version int
		var shown, price int64
		var synced, active bool
		if err := rows.Scan(&code, &audience, &days, &shown, &price, &version, &synced, &playID, &rzpPlan, &active); err != nil {
			return err
		}
		items = append(items, map[string]any{"code": code, "audience": audience, "days": days, "shownPaise": shown,
			"pricePaise": price, "priceVersion": version, "playSynced": synced, "playProductId": playID,
			"razorpayPlanId": rzpPlan, "active": active})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

// handleSetPrice adds a new price version: never edits a past order, and
// existing auto-renew subscriptions keep their agreed price (BR-09).
func (h *Handlers) handleSetPrice(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		PricePaise int64  `json:"pricePaise"`
		ShownPaise int64  `json:"shownPaise"`
		TOTP       string `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if in.PricePaise < 0 || in.ShownPaise < in.PricePaise || in.ShownPaise > 100_000_00 {
		return apperr.Field("pricePaise", "The shown price must be at least the price.")
	}
	code := chi.URLParam(r, "code")
	err := h.writeConfirmed(r.Context(), "prices", "edit", in.TOTP, func(tx pgx.Tx, st *Staff) error {
		var version int
		var price, shown int64
		err := tx.QueryRow(r.Context(), `SELECT version, price_paise, shown_paise FROM billing.prices WHERE plan_code = $1 ORDER BY version DESC LIMIT 1 FOR UPDATE`,
			code).Scan(&version, &price, &shown)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if e := tx.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM billing.plans WHERE code = $1)`, code).Scan(&exists); e != nil || !exists {
				return apperr.New(apperr.NotFound)
			}
		} else if err != nil {
			return err
		}
		now := h.d.Now()
		if _, err := tx.Exec(r.Context(), `INSERT INTO billing.prices (plan_code, version, price_paise, shown_paise, valid_from, created_by)
			VALUES ($1, $2, $3, $4, $5, $6)`, code, version+1, in.PricePaise, in.ShownPaise, now, st.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `UPDATE billing.plans SET active = true WHERE code = $1`, code); err != nil {
			return err
		}
		return Audit(r.Context(), tx, now, st.ID, "price.set", "plan:"+code, "",
			map[string]int64{"pricePaise": price, "shownPaise": shown}, map[string]int64{"pricePaise": in.PricePaise, "shownPaise": in.ShownPaise})
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) handlePromos(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "promoCodes", "view"); err != nil {
		return err
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT code, kind, value, used, total_limit, per_user_limit, first_purchase_only, paused
		FROM billing.promo_codes ORDER BY created_at DESC LIMIT 500`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var code, kind string
		var value, used int
		var total, perUser *int
		var first, paused bool
		if err := rows.Scan(&code, &kind, &value, &used, &total, &perUser, &first, &paused); err != nil {
			return err
		}
		items = append(items, map[string]any{"code": code, "kind": kind, "value": value, "used": used, "totalLimit": total,
			"perUserLimit": perUser, "firstPurchaseOnly": first, "paused": paused})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (h *Handlers) handleSavePromo(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Code              string     `json:"code"`
		Kind              string     `json:"kind"`
		Value             int        `json:"value"`
		TotalLimit        *int       `json:"totalLimit"`
		PerUserLimit      *int       `json:"perUserLimit"`
		FirstPurchaseOnly bool       `json:"firstPurchaseOnly"`
		StartsAt          *time.Time `json:"startsAt"`
		EndsAt            *time.Time `json:"endsAt"`
		MinPayablePaise   int64      `json:"minPayablePaise"`
		PlanCodes         []string   `json:"planCodes"`
		Roles             []string   `json:"roles"`
		PincodePrefixes   []string   `json:"pincodePrefixes"`
		TOTP              string     `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	code, ok := text.PromoCode(in.Code)
	if !ok {
		return apperr.Field("code", "Use 4 to 20 letters or digits.")
	}
	switch {
	case in.Kind == "percentOff" && (in.Value < 1 || in.Value > 100),
		in.Kind == "flatOff" && in.Value < 1,
		(in.Kind == "extraDays" || in.Kind == "freeTrial") && (in.Value < 0 || in.Value > 365):
		return apperr.Field("value", "This value is not allowed for the kind.")
	case in.Kind != "percentOff" && in.Kind != "flatOff" && in.Kind != "extraDays" && in.Kind != "freeTrial":
		return apperr.Field("kind", "Unknown kind.")
	}
	if (in.TotalLimit != nil && *in.TotalLimit < 1) || (in.PerUserLimit != nil && *in.PerUserLimit < 1) {
		return apperr.Field("totalLimit", "Limits must be at least 1.")
	}
	if in.PlanCodes == nil {
		in.PlanCodes = []string{}
	}
	if in.Roles == nil {
		in.Roles = []string{}
	}
	if in.PincodePrefixes == nil {
		in.PincodePrefixes = []string{}
	}
	err := h.writeConfirmed(r.Context(), "promoCodes", "create", in.TOTP, func(tx pgx.Tx, st *Staff) error {
		_, err := tx.Exec(r.Context(), `INSERT INTO billing.promo_codes (code, kind, value, starts_at, ends_at, total_limit, per_user_limit,
				first_purchase_only, min_payable_paise, plan_codes, roles, city_pincode_prefixes, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			ON CONFLICT (code) DO UPDATE SET kind = excluded.kind, value = excluded.value, starts_at = excluded.starts_at,
				ends_at = excluded.ends_at, total_limit = excluded.total_limit, per_user_limit = excluded.per_user_limit,
				first_purchase_only = excluded.first_purchase_only, min_payable_paise = excluded.min_payable_paise,
				plan_codes = excluded.plan_codes, roles = excluded.roles, city_pincode_prefixes = excluded.city_pincode_prefixes`,
			code, in.Kind, in.Value, in.StartsAt, in.EndsAt, in.TotalLimit, in.PerUserLimit, in.FirstPurchaseOnly, in.MinPayablePaise,
			in.PlanCodes, in.Roles, in.PincodePrefixes, h.d.Now())
		if err != nil {
			return err
		}
		in.TOTP = "" // checked above; a sign-in code is never kept in the audit log
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "promo.save", "promo:"+code, "", nil, in)
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) handlePausePromo(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Paused bool   `json:"paused"`
		TOTP   string `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	code := strings.ToUpper(chi.URLParam(r, "code"))
	// Pausing stops a discount and needs no code, so that it is quick.
	// Resuming gives the discount out again, as creating the code did, and
	// needs a fresh TOTP code like that.
	var totp *string
	if !in.Paused {
		totp = &in.TOTP
	}
	err := h.staffWrite(r.Context(), "promoCodes", "edit", totp, func(tx pgx.Tx, st *Staff) error {
		tag, err := tx.Exec(r.Context(), `UPDATE billing.promo_codes SET paused = $2 WHERE code = $1`, code, in.Paused)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return apperr.New(apperr.NotFound)
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "promo.paused", "promo:"+code, "", nil, map[string]bool{"paused": in.Paused})
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// Settings

func (h *Handlers) handleSettings(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "settings", "view"); err != nil {
		return err
	}
	snap := h.d.S()
	items := make([]map[string]any, 0, len(settings.Defs))
	for _, d := range settings.Defs {
		item := map[string]any{"key": d.Key, "group": d.Group, "label": d.Label, "description": d.Description,
			"kind": d.Kind, "value": snap.Value(d.Key)}
		if d.Kind == settings.Number {
			item["min"], item["max"] = d.Min, d.Max
		}
		if d.Kind == settings.Choice {
			item["options"] = d.Options
		}
		items = append(items, item)
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (h *Handlers) handleSetSetting(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Value any    `json:"value"`
		TOTP  string `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	key := chi.URLParam(r, "key")
	if _, ok := settings.Lookup(key); !ok {
		return apperr.New(apperr.NotFound)
	}
	before := h.d.S().Value(key)
	err := h.writeConfirmed(r.Context(), "settings", "edit", in.TOTP, func(tx pgx.Tx, st *Staff) error {
		v, err := h.d.Settings.Save(r.Context(), tx, key, in.Value, st.ID, h.d.Now())
		if err != nil {
			return apperr.Field("value", err.Error())
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "setting.set", "setting:"+key, "", before, v)
	})
	if err != nil {
		return err
	}
	if err := h.d.Settings.Load(r.Context()); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// Staff

func (h *Handlers) handleStaffList(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "staff", "view"); err != nil {
		return err
	}
	rows, err := h.d.Pool.Query(r.Context(), staffSelect+` ORDER BY is_super_admin DESC, name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []*Staff{}
	for rows.Next() {
		st, _, _, _, err := scanStaff(rows)
		if err != nil {
			return err
		}
		items = append(items, st)
	}
	return httpx.OK(w, map[string]any{"items": items})
}

// handleSaveStaff creates an Admin (emailed a temporary password and TOTP
// key) or changes one's name, permissions or disabled state. Disabling
// revokes the staff member's sessions at once (section 3.4).
func (h *Handlers) handleSaveStaff(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		ID          string              `json:"id"`
		Name        string              `json:"name"`
		Email       string              `json:"email"`
		Disabled    bool                `json:"disabled"`
		Permissions map[string][]string `json:"permissions"`
		TOTP        string              `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	action := "edit"
	if in.ID == "" {
		action = "create"
	}
	err := h.writeConfirmed(r.Context(), "staff", action, in.TOTP, func(tx pgx.Tx, st *Staff) error {
		ctx := r.Context()
		now := h.d.Now()
		if in.ID == "" {
			if err := grantable(st, nil, cleanPermissions(in.Permissions)); err != nil {
				return err
			}
			password, secret, id, err := CreateStaff(ctx, h.d, tx, in.Email, in.Name, false, in.Permissions)
			if err != nil {
				return err
			}
			if err := Audit(ctx, tx, now, st.ID, "staff.create", "staff:"+id, "", nil, cleanPermissions(in.Permissions)); err != nil {
				return err
			}
			// Sent during the request, never stored: a failed email rolls the
			// account back so it can be created again.
			return h.d.Mail.Send(ctx, messaging.Email{To: strings.ToLower(strings.TrimSpace(in.Email)), ToName: in.Name,
				Subject: "Your BricksMela staff account",
				Text: "Hello " + in.Name + ",\n\nA BricksMela staff account was created for you.\n\nTemporary password: " + password +
					"\nAuthenticator key (add it to Google Authenticator or a similar app): " + secret +
					"\n\nSign in to the BricksMela admin app with your email, this password and the 6-digit code from your authenticator app. Keep these private and do not forward this email."})
		}
		if !ids.Valid(in.ID) {
			return apperr.New(apperr.NotFound)
		}
		target, _, _, _, err := scanStaff(tx.QueryRow(ctx, staffSelect+` WHERE id = $1 FOR UPDATE`, in.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.NotFound)
		}
		if err != nil {
			return err
		}
		if target.IsSuperAdmin && !st.IsSuperAdmin {
			return apperr.New(apperr.Forbidden)
		}
		if target.ID == st.ID && in.Disabled {
			return apperr.Msg(apperr.Conflict, "You cannot disable your own account.")
		}
		if err := grantable(st, target.Permissions, cleanPermissions(in.Permissions)); err != nil {
			return err
		}
		n, ok := text.FullName(in.Name)
		if !ok {
			return apperr.Field("name", "Enter the full name.")
		}
		perms, _ := json.Marshal(cleanPermissions(in.Permissions))
		if _, err := tx.Exec(ctx, `UPDATE admin.staff SET name = $2, disabled = $3, permissions = $4, updated_at = $5 WHERE id = $1`,
			in.ID, n, in.Disabled, perms, now); err != nil {
			return err
		}
		if in.Disabled {
			rows, err := tx.Query(ctx, `SELECT id::text FROM admin.staff_sessions WHERE staff_id = $1 AND revoked_at IS NULL`, in.ID)
			if err != nil {
				return err
			}
			sids, err := db.Strings(rows)
			if err != nil {
				return err
			}
			for _, sid := range sids {
				if err := h.revoke(ctx, tx, sid); err != nil {
					return err
				}
			}
		}
		return Audit(ctx, tx, now, st.ID, "staff.update", "staff:"+in.ID, "", target,
			map[string]any{"name": n, "disabled": in.Disabled, "permissions": cleanPermissions(in.Permissions)})
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// grantable refuses permissions the acting Admin does not hold. An Admin who
// manages staff can pass on what they have, never more: otherwise "edit
// staff" alone would let them give every permission to their own account or
// to a second one (section 3.4, least privilege). Permissions the target
// already has may stay; the Super Admin grants anything.
func grantable(st *Staff, had, next map[string][]string) error {
	if st.IsSuperAdmin {
		return nil
	}
	for feature, actions := range next {
		for _, action := range actions {
			if !slices.Contains(had[feature], action) && !st.Can(feature, action) {
				return apperr.Msg(apperr.Forbidden, "You can give only the permissions you have yourself.")
			}
		}
	}
	return nil
}

func (h *Handlers) handleAudit(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "audit", "view"); err != nil {
		return err
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if text.Len(q) > 100 {
		return apperr.Field("q", "Too long.")
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT a.id::text, a.at, coalesce(s.name, 'System'), a.action, a.target, a.reason,
			coalesce(a.before::text, ''), coalesce(a.after::text, '')
		FROM admin.audit_log a LEFT JOIN admin.staff s ON s.id = a.staff_id
		WHERE $1 = '' OR a.action ILIKE '%' || $1 || '%' OR a.target ILIKE '%' || $1 || '%' OR s.name ILIKE '%' || $1 || '%'
		ORDER BY a.at DESC LIMIT 200`, strings.NewReplacer(`%`, `\%`, `_`, `\_`).Replace(q))
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, name, action, target, reason, before, after string
		var at time.Time
		if err := rows.Scan(&id, &at, &name, &action, &target, &reason, &before, &after); err != nil {
			return err
		}
		items = append(items, map[string]any{"id": id, "at": at, "staffName": name, "action": action, "target": target,
			"reason": reason, "before": before, "after": after})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

// Content

func (h *Handlers) handleFAQList(w http.ResponseWriter, r *http.Request) error {
	if _, err := h.require(r.Context(), "content", "view"); err != nil {
		return err
	}
	rows, err := h.d.Pool.Query(r.Context(), `SELECT id::text, category, question, answer, published FROM content.faq_articles ORDER BY category, position, question`)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, cat, q, a string
		var pub bool
		if err := rows.Scan(&id, &cat, &q, &a, &pub); err != nil {
			return err
		}
		items = append(items, map[string]any{"id": id, "category": cat, "question": q, "answer": a, "published": pub})
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (h *Handlers) handleSaveFAQ(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		ID        string `json:"id"`
		Category  string `json:"category"`
		Question  string `json:"question"`
		Answer    string `json:"answer"`
		Published bool   `json:"published"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if _, err := h.require(r.Context(), "content", createOrEdit(in.ID)); err != nil {
		return err
	}
	in.Category, in.Question, in.Answer = text.Clean(in.Category), text.Clean(in.Question), text.Clean(in.Answer)
	if in.Category == "" || in.Question == "" || in.Answer == "" || text.Len(in.Question) > 300 || text.Len(in.Answer) > 5000 || text.Len(in.Category) > 60 {
		return apperr.Field("question", "Category, question and answer are required.")
	}
	action := "edit"
	if in.ID == "" {
		action, in.ID = "create", ids.New()
	} else if !ids.Valid(in.ID) {
		return apperr.New(apperr.NotFound)
	}
	err := h.write(r.Context(), "content", action, func(tx pgx.Tx, st *Staff) error {
		_, err := tx.Exec(r.Context(), `INSERT INTO content.faq_articles (id, category, question, answer, published, updated_at) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO UPDATE SET category = excluded.category, question = excluded.question, answer = excluded.answer,
				published = excluded.published, updated_at = excluded.updated_at`, in.ID, in.Category, in.Question, in.Answer, in.Published, h.d.Now())
		if err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "faq.save", "faq:"+in.ID, "", nil, in)
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) handleDeleteFAQ(w http.ResponseWriter, r *http.Request) error {
	id := chi.URLParam(r, "id")
	if !ids.Valid(id) {
		return apperr.New(apperr.NotFound)
	}
	err := h.write(r.Context(), "content", "delete", func(tx pgx.Tx, st *Staff) error {
		if _, err := tx.Exec(r.Context(), `DELETE FROM content.faq_articles WHERE id = $1`, id); err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "faq.delete", "faq:"+id, "", nil, nil)
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// handlePublishLegal publishes a new, legally reviewed version of a legal
// document; a material change asks every user to accept it again.
func (h *Handlers) handlePublishLegal(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Type     string `json:"type"`
		Title    string `json:"title"`
		Material bool   `json:"material"`
		Sections []struct {
			Heading string `json:"heading"`
			Body    string `json:"body"`
		} `json:"sections"`
		TOTP string `json:"totp"`
	}
	if err := httpx.Decode(r, &in, 512<<10); err != nil {
		return err
	}
	if in.Type != "terms" && in.Type != "privacy" && in.Type != "refund" {
		return apperr.Field("type", "Choose terms, privacy or refund.")
	}
	if text.Clean(in.Title) == "" || len(in.Sections) == 0 {
		return apperr.Field("sections", "A title and at least one section are required.")
	}
	sections, _ := json.Marshal(in.Sections)
	err := h.writeConfirmed(r.Context(), "content", "approve", in.TOTP, func(tx pgx.Tx, st *Staff) error {
		var version int
		if err := tx.QueryRow(r.Context(), `SELECT coalesce(max(version), 0) + 1 FROM content.legal_documents WHERE type = $1`, in.Type).Scan(&version); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `INSERT INTO content.legal_documents (type, version, title, sections, material, published_at)
			VALUES ($1, $2, $3, $4, $5, $6)`, in.Type, version, text.Clean(in.Title), sections, in.Material, h.d.Now()); err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "legal.publish", "legal:"+in.Type, "", nil, map[string]any{"version": version, "material": in.Material})
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) handleWordList(w http.ResponseWriter, r *http.Request) error {
	kind := chi.URLParam(r, "kind")
	if kind != "blocked" && kind != "abusive" {
		return apperr.New(apperr.NotFound)
	}
	var in struct {
		Phrases []string `json:"phrases"`
	}
	if err := httpx.Decode(r, &in, 256<<10); err != nil {
		return err
	}
	err := h.write(r.Context(), "content", "edit", func(tx pgx.Tx, st *Staff) error {
		if _, err := tx.Exec(r.Context(), `DELETE FROM content.word_lists WHERE kind = $1`, kind); err != nil {
			return err
		}
		for _, p := range in.Phrases {
			if p = text.CollapseSpaces(text.Clean(p)); p != "" && text.Len(p) <= 80 {
				if _, err := tx.Exec(r.Context(), `INSERT INTO content.word_lists (kind, phrase) VALUES ($1, $2) ON CONFLICT DO NOTHING`, kind, p); err != nil {
					return err
				}
			}
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "wordList.set", "wordList:"+kind, "", nil, map[string]int{"count": len(in.Phrases)})
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (h *Handlers) handleReasonCodes(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Items []struct {
			Code     string `json:"code"`
			Label    string `json:"label"`
			Decision string `json:"decision"`
			Active   bool   `json:"active"`
		} `json:"items"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	err := h.write(r.Context(), "content", "edit", func(tx pgx.Tx, st *Staff) error {
		for i, it := range in.Items {
			if it.Code == "" || len(it.Code) > 40 || text.Clean(it.Label) == "" || !contains(moderation.Decisions, it.Decision) || it.Decision == "approve" {
				return apperr.Field("items", "Every reason needs a code, a label and a decision other than approve.")
			}
			if _, err := tx.Exec(r.Context(), `INSERT INTO content.reason_codes (code, label, decision, position, active) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (code) DO UPDATE SET label = excluded.label, decision = excluded.decision, position = excluded.position, active = excluded.active`,
				it.Code, text.Clean(it.Label), it.Decision, i, it.Active); err != nil {
				return err
			}
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "reasonCodes.set", "reasonCodes", "", nil, in.Items)
	})
	if err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// handleSaveLocality adds or corrects a locality, its PIN codes, centre and
// aliases (section 21.4 A); the dictionary reloads within seconds.
func (h *Handlers) handleSaveLocality(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		City     string   `json:"city"`
		State    string   `json:"state"`
		District string   `json:"district"`
		Pincodes []string `json:"pincodes"`
		Lat      float64  `json:"lat"`
		Lng      float64  `json:"lng"`
		Aliases  []struct {
			Alias string `json:"alias"`
			Kind  string `json:"kind"`
		} `json:"aliases"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if _, err := h.require(r.Context(), "content", createOrEdit(in.ID)); err != nil {
		return err
	}
	in.Name, in.City, in.State = text.CollapseSpaces(text.Clean(in.Name)), text.CollapseSpaces(text.Clean(in.City)), text.CollapseSpaces(text.Clean(in.State))
	if in.Name == "" || in.City == "" || in.State == "" || in.Lat < 6 || in.Lat > 37.5 || in.Lng < 68 || in.Lng > 97.5 {
		return apperr.Field("name", "Name, city, state and a centre point in India are required.")
	}
	for _, p := range in.Pincodes {
		if !text.Pincode(p) {
			return apperr.Field("pincodes", "Every PIN code must be 6 digits.")
		}
	}
	action := "edit"
	if in.ID == "" {
		action, in.ID = "create", ids.New()
	} else if !ids.Valid(in.ID) {
		return apperr.New(apperr.NotFound)
	}
	err := h.write(r.Context(), "content", action, func(tx pgx.Tx, st *Staff) error {
		ctx := r.Context()
		now := h.d.Now()
		// A new city is centred on its first locality, so city-wide searches
		// rank by distance; a centre staff set is kept.
		var cityID string
		err := tx.QueryRow(ctx, `INSERT INTO catalog.cities (id, name, state, centre)
			VALUES ($1, $2, $3, ST_SetSRID(ST_MakePoint($4, $5), 4326)::geography)
			ON CONFLICT (name, state) DO UPDATE SET centre = coalesce(catalog.cities.centre, excluded.centre)
			RETURNING id::text`, ids.New(), in.City, in.State, in.Lng, in.Lat).Scan(&cityID)
		if err != nil {
			return err
		}
		if in.Pincodes == nil {
			in.Pincodes = []string{}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO catalog.localities (id, name, city_id, district, pincodes, centre, updated_at)
			VALUES ($1, $2, $3, $4, $5, ST_SetSRID(ST_MakePoint($6, $7), 4326)::geography, $8)
			ON CONFLICT (id) DO UPDATE SET name = excluded.name, city_id = excluded.city_id, district = excluded.district,
				pincodes = excluded.pincodes, centre = excluded.centre, updated_at = excluded.updated_at`,
			in.ID, in.Name, cityID, in.District, in.Pincodes, in.Lng, in.Lat, now); err != nil {
			if db.UniqueViolation(err, "") {
				return apperr.Msg(apperr.Conflict, "This city already has a locality with that name.")
			}
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM catalog.locality_aliases WHERE locality_id = $1`, in.ID); err != nil {
			return err
		}
		for _, a := range in.Aliases {
			alias := text.CollapseSpaces(text.Clean(a.Alias))
			kind := a.Kind
			if kind != "oldName" && kind != "short" && kind != "landmark" && kind != "misspelling" {
				kind = "short"
			}
			if alias != "" && text.Len(alias) <= 80 {
				if _, err := tx.Exec(ctx, `INSERT INTO catalog.locality_aliases (id, locality_id, alias, kind) VALUES ($1, $2, $3, $4)
					ON CONFLICT DO NOTHING`, ids.New(), in.ID, alias, kind); err != nil {
					return err
				}
			}
		}
		// Listings already live there are filed under the locality at once.
		if err := h.d.Jobs.InsertTx(ctx, tx, listing.RelocateArgs{LocalityID: in.ID, Pincodes: in.Pincodes}, nil); err != nil {
			return err
		}
		return Audit(ctx, tx, now, st.ID, "locality.save", "locality:"+in.ID, "", nil, in)
	})
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]string{"id": in.ID})
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Jobs

// SanctionExpiryArgs ends timed suspensions and restores the listings.
type SanctionExpiryArgs struct{}

func (SanctionExpiryArgs) Kind() string { return "admin.sanctionExpiry" }
func (SanctionExpiryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault}
}

// SanctionExpiryWorker runs SanctionExpiryArgs jobs.
type SanctionExpiryWorker struct {
	river.WorkerDefaults[SanctionExpiryArgs]
	H *Handlers
}

func (w *SanctionExpiryWorker) Work(ctx context.Context, _ *river.Job[SanctionExpiryArgs]) error {
	h := w.H
	rows, err := h.d.Pool.Query(ctx, `SELECT id::text FROM identity.users WHERE status = 'suspended' AND suspended_until <= $1 LIMIT 500`, h.d.Now())
	if err != nil {
		return err
	}
	list, err := db.Strings(rows)
	if err != nil {
		return err
	}
	for _, id := range list {
		err := db.Tx(ctx, h.d.Pool, func(tx pgx.Tx) error {
			if err := h.ids.Reinstate(ctx, tx, id); err != nil {
				if apperr.Is(err, apperr.Conflict) {
					return nil
				}
				return err
			}
			if err := h.listings.RestorePublisher(ctx, tx, id); err != nil {
				return err
			}
			return Audit(ctx, tx, h.d.Now(), "", "user.suspensionEnded", "user:"+id, "", nil, nil)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// ChallengeCleanupArgs removes expired staff sign-in challenges.
type ChallengeCleanupArgs struct{}

func (ChallengeCleanupArgs) Kind() string { return "admin.challengeCleanup" }
func (ChallengeCleanupArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault}
}

// ChallengeCleanupWorker runs ChallengeCleanupArgs jobs.
type ChallengeCleanupWorker struct {
	river.WorkerDefaults[ChallengeCleanupArgs]
	H *Handlers
}

func (w *ChallengeCleanupWorker) Work(ctx context.Context, _ *river.Job[ChallengeCleanupArgs]) error {
	_, err := w.H.d.Pool.Exec(ctx, `DELETE FROM admin.challenges WHERE expires_at < $1`, w.H.d.Now())
	return err
}

// caseDocuments are the documents the publisher sent for this review, each
// with a signed link valid 10 minutes (private bucket, SEC-09).
func (h *Handlers) caseDocuments(ctx context.Context, listingID string) ([]map[string]any, error) {
	rows, err := h.d.Pool.Query(ctx, `SELECT id::text, object_key, content_type, bytes, uploaded_at FROM moderation.documents
		WHERE listing_id = $1 AND decided_at IS NULL AND uploaded_at IS NOT NULL ORDER BY uploaded_at`, listingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, key, contentType string
		var size int
		var at time.Time
		if err := rows.Scan(&id, &key, &contentType, &size, &at); err != nil {
			return nil, err
		}
		url, err := h.d.Objects.PresignGet(h.d.Cfg.R2PrivateBucket, key, 10*time.Minute)
		if err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"id": id, "contentType": contentType, "bytes": size, "uploadedAt": at, "url": url})
	}
	return out, rows.Err()
}

// handleConfirmDuplicate confirms that a listing and another are the same
// property (BR-34, MOD-04).
func (h *Handlers) handleConfirmDuplicate(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Of string `json:"of"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	id := chi.URLParam(r, "id")
	err := h.write(r.Context(), "moderation", "approve", func(tx pgx.Tx, st *Staff) error {
		if err := h.mod.ConfirmDuplicate(r.Context(), tx, id, in.Of); err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "moderation.confirmDuplicate", "listing:"+id, "same property as listing:"+in.Of, nil, nil)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// handleSeparate takes a listing out of its duplicate group.
func (h *Handlers) handleSeparate(w http.ResponseWriter, r *http.Request) error {
	id := chi.URLParam(r, "id")
	err := h.write(r.Context(), "moderation", "approve", func(tx pgx.Tx, st *Staff) error {
		if err := h.mod.Separate(r.Context(), tx, id); err != nil {
			return err
		}
		return Audit(r.Context(), tx, h.d.Now(), st.ID, "moderation.separateDuplicate", "listing:"+id, "", nil, nil)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
