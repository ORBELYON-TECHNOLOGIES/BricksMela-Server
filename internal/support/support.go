// Package support is help and trust content: FAQ, versioned legal
// documents, support tickets (SUP) and Download my data (DATA-01).
package support

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/identity"
	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
)

// Service is the support module: help articles, legal documents, tickets and
// Download my data.
type Service struct {
	d   *core.Deps
	ids *identity.Service
}

// New builds the support module.
func New(d *core.Deps, ident *identity.Service) *Service { return &Service{d: d, ids: ident} }

// Mount registers the help, legal and support routes.
func (s *Service) Mount(r chi.Router) {
	r.Get("/help/faq", httpx.H(s.handleFAQ))
	r.Get("/legal/{type}", httpx.H(s.handleLegal))
	r.Get("/support/categories", httpx.H(s.handleCategories))
	r.Get("/support/tickets", httpx.H(s.handleTickets))
	r.Post("/support/tickets", httpx.H(s.handleCreateTicket))
	r.Post("/support/tickets/{id}/messages", httpx.H(s.handleReply))
	r.Post("/webhooks/support-email", httpx.H(s.handleInboundEmail))
	r.Post("/me/data-export", httpx.H(s.handleExport))
}

// FAQ and legal

// FAQ is one published help article.
type FAQ struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// FAQ returns the published help articles, or only those that contain q.
func (s *Service) FAQ(ctx context.Context, q string) ([]FAQ, error) {
	q = strings.TrimSpace(q)
	if text.Len(q) > 100 {
		return nil, apperr.Field("q", "Too long.")
	}
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text, category, question, answer FROM content.faq_articles
		WHERE published AND ($1 = '' OR question ILIKE '%' || $1 || '%' OR answer ILIKE '%' || $1 || '%')
		ORDER BY category, position, question LIMIT 200`, text.EscapeLike(q))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []FAQ{}
	for rows.Next() {
		var f FAQ
		if err := rows.Scan(&f.ID, &f.Category, &f.Question, &f.Answer); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Legal is the current version of a legal document.
func (s *Service) Legal(ctx context.Context, docType string) (map[string]any, error) {
	if docType != "terms" && docType != "privacy" && docType != "refund" {
		return nil, apperr.New(apperr.NotFound)
	}
	var version int
	var title string
	var sections []byte
	var published time.Time
	err := s.d.Pool.QueryRow(ctx, `SELECT version, title, sections, published_at FROM content.legal_documents
		WHERE type = $1 ORDER BY version DESC LIMIT 1`, docType).Scan(&version, &title, &sections, &published)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.NotFound)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"type": docType, "version": version, "title": title, "publishedAt": published,
		"sections": json.RawMessage(sections)}, nil
}

func (s *Service) handleFAQ(w http.ResponseWriter, r *http.Request) error {
	items, err := s.FAQ(r.Context(), r.URL.Query().Get("q"))
	if err != nil {
		return err
	}
	httpx.Public(w, 5*time.Minute)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

func (s *Service) handleLegal(w http.ResponseWriter, r *http.Request) error {
	doc, err := s.Legal(r.Context(), chi.URLParam(r, "type"))
	if err != nil {
		return err
	}
	httpx.Public(w, 5*time.Minute)
	httpx.WriteJSON(w, http.StatusOK, doc)
	return nil
}

// Tickets

// Category is a ticket category staff edit without a release (section 21).
type Category struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// Categories lists the categories offered when opening a ticket, in order.
func Categories(ctx context.Context, q db.Querier) ([]Category, error) {
	rows, err := q.Query(ctx, `SELECT code, label FROM content.ticket_categories WHERE active ORDER BY position, code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Category{}
	for rows.Next() {
		var c Category
		if err := rows.Scan(&c.Code, &c.Label); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Ticket is a support ticket (bm_api ticketFromJson).
type Ticket struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	// The category's current label; a ticket keeps its category even after
	// staff switch that category off.
	CategoryLabel string     `json:"categoryLabel"`
	Status        string     `json:"status"`
	CreatedAt     time.Time  `json:"createdAt"`
	ResolvedAt    *time.Time `json:"resolvedAt"`
	Messages      []Message  `json:"messages"`
	UserID        string     `json:"-"`
	UserName      string     `json:"-"`
	Source        string     `json:"-"` // app, email (SUP-02)
}

// Message is one message of a ticket's conversation.
type Message struct {
	Text      string    `json:"text"`
	At        time.Time `json:"at"`
	FromStaff bool      `json:"fromStaff"`
}

// ReopenWindow is how long a resolved ticket can still be reopened by a
// reply; after it the ticket is closed (SUP-01).
const ReopenWindow = 7 * 24 * time.Hour

// The ticket list, by who asks. Each filter is its own statement: one
// statement with "(t.user_id = $1 OR $1 is empty)" reads the whole table
// once it is prepared, because the planner can no longer tell which branch
// applies.
const (
	ticketColumns = `SELECT t.id::text, t.category, coalesce(c.label, t.category), t.status, t.created_at, t.resolved_at,
			coalesce(t.user_id::text, ''), coalesce(u.full_name, t.email), t.source
		FROM support.tickets t LEFT JOIN identity.users u ON u.id = t.user_id
			LEFT JOIN content.ticket_categories c ON c.code = t.category `
	ticketOrder = ` AND ($1 OR t.status NOT IN ('resolved', 'closed')) ORDER BY t.updated_at DESC LIMIT 500`

	ticketsAll       = ticketColumns + `WHERE TRUE` + ticketOrder
	ticketsOfUser    = ticketColumns + `WHERE t.user_id = $2::uuid` + ticketOrder
	ticketByID       = ticketColumns + `WHERE t.id = $2::uuid` + ticketOrder
	ticketOfUserByID = ticketColumns + `WHERE t.user_id = $2::uuid AND t.id = $3::uuid` + ticketOrder
)

// Load reads tickets with their messages; userID "" means every ticket
// (staff), newest activity first.
func Load(ctx context.Context, q db.Querier, userID, onlyID string, openOnly bool) ([]*Ticket, error) {
	var (
		rows pgx.Rows
		err  error
	)
	switch {
	case userID != "" && onlyID != "":
		rows, err = q.Query(ctx, ticketOfUserByID, !openOnly, userID, onlyID)
	case userID != "":
		rows, err = q.Query(ctx, ticketsOfUser, !openOnly, userID)
	case onlyID != "":
		rows, err = q.Query(ctx, ticketByID, !openOnly, onlyID)
	default:
		rows, err = q.Query(ctx, ticketsAll, !openOnly)
	}
	if err != nil {
		return nil, err
	}
	var out []*Ticket
	index := map[string]*Ticket{}
	var idList []string
	for rows.Next() {
		t := &Ticket{Messages: []Message{}}
		if err := rows.Scan(&t.ID, &t.Category, &t.CategoryLabel, &t.Status, &t.CreatedAt, &t.ResolvedAt, &t.UserID, &t.UserName,
			&t.Source); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, t)
		index[t.ID] = t
		idList = append(idList, t.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(idList) == 0 {
		return []*Ticket{}, nil
	}
	m, err := q.Query(ctx, `SELECT ticket_id::text, text, from_staff, at FROM support.messages WHERE ticket_id = ANY ($1::uuid[]) ORDER BY at`, idList)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	for m.Next() {
		var id string
		var msg Message
		if err := m.Scan(&id, &msg.Text, &msg.FromStaff, &msg.At); err != nil {
			return nil, err
		}
		index[id].Messages = append(index[id].Messages, msg)
	}
	return out, m.Err()
}

func cleanMessage(v string) (string, error) {
	v = text.Clean(v)
	if v == "" || text.Len(v) > 2000 {
		return "", apperr.Field("message", "Write 1 to 2,000 characters.")
	}
	return v, nil
}

// CreateTicket opens a ticket (up to 10 a day).
func (s *Service) CreateTicket(ctx context.Context, p auth.Principal, key, category, message string) (*Ticket, error) {
	var offered bool
	if err := s.d.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM content.ticket_categories WHERE code = $1 AND active)`,
		category).Scan(&offered); err != nil {
		return nil, err
	}
	if !offered {
		return nil, apperr.Field("category", "Choose a category.")
	}
	message, err := cleanMessage(message)
	if err != nil {
		return nil, err
	}
	hash, err := httpx.RequestHash([]string{category, message})
	if err != nil {
		return nil, err
	}
	// A retry returns the ticket it opened; the same key for another message
	// is refused.
	var first string
	var stored []byte
	err = s.d.Pool.QueryRow(ctx, `SELECT id::text, request_hash FROM support.tickets WHERE user_id = $1 AND idempotency_key = $2`,
		p.UserID, key).Scan(&first, &stored)
	if err == nil {
		if err := httpx.SameRequest(stored, hash); err != nil {
			return nil, err
		}
		list, err := Load(ctx, s.d.Pool, p.UserID, first, false)
		if err != nil {
			return nil, err
		}
		if len(list) == 1 {
			return list[0], nil
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if _, ok, err := s.d.KV.Daily(ctx, "tickets:"+p.UserID, s.d.S().Int(settings.RateTicketsDay)); err != nil {
		return nil, err
	} else if !ok {
		return nil, apperr.New(apperr.DailyLimit)
	}
	id := ids.New()
	now := s.d.Now()
	var out *Ticket
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO support.tickets (id, user_id, category, status, created_at, updated_at, idempotency_key, request_hash)
			VALUES ($1, $2, $3, 'open', $4, $4, $5, $6)`, id, p.UserID, category, now, key, hash)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO support.messages (ticket_id, text, from_staff, at) VALUES ($1, $2, false, $3)`, id, message, now); err != nil {
			return err
		}
		list, err := Load(ctx, tx, p.UserID, id, false)
		if err == nil && len(list) == 1 {
			out = list[0]
		}
		return err
	})
	return out, err
}

// UserReply adds the user's message to their open ticket.
func (s *Service) UserReply(ctx context.Context, p auth.Principal, ticketID, message string) (*Ticket, error) {
	if !ids.Valid(ticketID) {
		return nil, apperr.New(apperr.NotFound)
	}
	message, err := cleanMessage(message)
	if err != nil {
		return nil, err
	}
	if err := s.d.Limit(ctx, "ticket:reply", 20); err != nil {
		return nil, err
	}
	var out *Ticket
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var status string
		var resolvedAt *time.Time
		err := tx.QueryRow(ctx, `SELECT status, resolved_at FROM support.tickets WHERE id = $1 AND user_id = $2 FOR UPDATE`, ticketID, p.UserID).
			Scan(&status, &resolvedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.NotFound)
		}
		if err != nil {
			return err
		}
		now := s.d.Now()
		// Resolved tickets can be reopened for 7 days, then they close (SUP-01).
		if status == "closed" || status == "resolved" && resolvedAt != nil && now.Sub(*resolvedAt) >= ReopenWindow {
			return apperr.Msg(apperr.Conflict, "This ticket is closed. Please open a new one.")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO support.messages (ticket_id, text, from_staff, at) VALUES ($1, $2, false, $3)`, ticketID, message, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE support.tickets SET status = 'open', resolved_at = NULL, updated_at = $2 WHERE id = $1`, ticketID, now); err != nil {
			return err
		}
		list, err := Load(ctx, tx, p.UserID, ticketID, false)
		if err == nil && len(list) == 1 {
			out = list[0]
		}
		return err
	})
	return out, err
}

// StaffReply answers a ticket and may resolve it; the user gets a push.
func (s *Service) StaffReply(ctx context.Context, tx pgx.Tx, staffID, ticketID, message string, resolve bool) error {
	if !ids.Valid(ticketID) {
		return apperr.New(apperr.NotFound)
	}
	message, err := cleanMessage(message)
	if err != nil {
		return err
	}
	var userID *string
	var email string
	if err := tx.QueryRow(ctx, `SELECT user_id::text, email FROM support.tickets WHERE id = $1 FOR UPDATE`, ticketID).Scan(&userID, &email); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.NotFound)
		}
		return err
	}
	now := s.d.Now()
	if _, err := tx.Exec(ctx, `INSERT INTO support.messages (ticket_id, text, from_staff, staff_id, at) VALUES ($1, $2, true, $3, $4)`,
		ticketID, message, staffID, now); err != nil {
		return err
	}
	status := "waitingForUser"
	if resolve {
		status = "resolved"
	}
	if _, err := tx.Exec(ctx, `UPDATE support.tickets SET status = $2, updated_at = $3,
		resolved_at = CASE WHEN $2 = 'resolved' THEN $3 ELSE resolved_at END WHERE id = $1`, ticketID, status, now); err != nil {
		return err
	}
	if userID == nil {
		// An emailed ticket (SUP-02) is answered by email.
		if email == "" {
			return nil
		}
		return notify.EmailTx(ctx, s.d, tx, notify.EmailArgs{To: email,
			Subject: "Re: your message to BricksMela support [ticket " + ticketID[len(ticketID)-8:] + "]",
			Text:    message + "\n\nBricksMela Support"})
	}
	return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: *userID, Type: "support", Title: "Support replied",
		Body: "We replied to your support ticket.", Data: map[string]string{"ticketId": ticketID}})
}

// handleCategories answers the same for everyone, so it may be cached briefly.
func (s *Service) handleCategories(w http.ResponseWriter, r *http.Request) error {
	items, err := Categories(r.Context(), s.d.Pool)
	if err != nil {
		return err
	}
	httpx.Public(w, time.Minute)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

func (s *Service) handleTickets(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	items, err := Load(r.Context(), s.d.Pool, p.UserID, "", false)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleCreateTicket(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	key, err := httpx.IdempotencyKey(r)
	if err != nil {
		return err
	}
	var in struct {
		Category string `json:"category"`
		Message  string `json:"message"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	t, err := s.CreateTicket(r.Context(), p, key, in.Category, in.Message)
	if err != nil {
		return err
	}
	return httpx.OK(w, t)
}

func (s *Service) handleReply(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Message string `json:"message"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	t, err := s.UserReply(r.Context(), p, chi.URLParam(r, "id"), in.Message)
	if err != nil {
		return err
	}
	return httpx.OK(w, t)
}

// Download my data

// ExportArgs prepares a ZIP of the user's data.
type ExportArgs struct {
	ExportID string `json:"exportId"`
}

func (ExportArgs) Kind() string { return "privacy.export" }
func (ExportArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueHeavy, MaxAttempts: 5}
}

// RequestExport queues a data export (one a day).
func (s *Service) RequestExport(ctx context.Context, userID, by string) error {
	if _, ok, err := s.d.KV.Daily(ctx, "export:"+userID, 1); err != nil {
		return err
	} else if !ok {
		return apperr.Msg(apperr.DailyLimit, "Your data is already being prepared. We will email you when it is ready.")
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		id := ids.New()
		if _, err := tx.Exec(ctx, `INSERT INTO privacy.data_exports (id, user_id, requested_by, status, requested_at) VALUES ($1, $2, $3, 'pending', $4)`,
			id, userID, by, s.d.Now()); err != nil {
			return err
		}
		return s.d.Jobs.InsertTx(ctx, tx, ExportArgs{ExportID: id}, nil)
	})
}

func (s *Service) handleExport(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	if err := s.RequestExport(r.Context(), p.UserID, "user"); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

// ExportWorker builds the ZIP of JSON files, stores it privately and emails
// a link valid for 7 days. Phone numbers of other people are never included.
type ExportWorker struct {
	river.WorkerDefaults[ExportArgs]
	S *Service
}

func (w *ExportWorker) Work(ctx context.Context, job *river.Job[ExportArgs]) error {
	s := w.S
	var userID string
	if err := s.d.Pool.QueryRow(ctx, `SELECT user_id::text FROM privacy.data_exports WHERE id = $1`, job.Args.ExportID).Scan(&userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	user, err := s.ids.Load(ctx, s.d.Pool, userID)
	if err != nil {
		return nil // account gone
	}
	files := map[string]string{
		"account.json":         `SELECT to_jsonb(u) - 'password_hash' - 'google_sub' FROM identity.users u WHERE id = $1`,
		"listings.json":        `SELECT coalesce(jsonb_agg(jsonb_build_object('id', id, 'status', status, 'content', content, 'createdAt', created_at, 'publishedAt', published_at)), '[]') FROM listing.listings WHERE publisher_id = $1`,
		"favourites.json":      `SELECT coalesce(jsonb_agg(jsonb_build_object('listingId', listing_id, 'at', created_at)), '[]') FROM engagement.favourites WHERE user_id = $1`,
		"tags.json":            `SELECT coalesce(jsonb_agg(jsonb_build_object('listingId', listing_id, 'message', message, 'shareCall', share_call, 'shareWhatsApp', share_whatsapp, 'at', created_at, 'withdrawnAt', withdrawn_at)), '[]') FROM engagement.leads WHERE tenant_id = $1`,
		"reviews.json":         `SELECT coalesce(jsonb_agg(jsonb_build_object('listingId', listing_id, 'stars', stars, 'text', text, 'at', created_at)), '[]') FROM engagement.reviews WHERE tenant_id = $1`,
		"saved_searches.json":  `SELECT coalesce(jsonb_agg(query), '[]') FROM search.saved_searches WHERE user_id = $1`,
		"orders.json":          `SELECT coalesce(jsonb_agg(jsonb_build_object('id', id, 'plan', plan_code, 'totalPaise', total_paise, 'state', state, 'at', created_at)), '[]') FROM billing.orders WHERE user_id = $1`,
		"invoices.json":        `SELECT coalesce(jsonb_agg(to_jsonb(i) - 'pdf_key'), '[]') FROM billing.invoices i WHERE user_id = $1`,
		"support_tickets.json": `SELECT coalesce(jsonb_agg(jsonb_build_object('id', t.id, 'category', t.category, 'status', t.status, 'messages', (SELECT jsonb_agg(jsonb_build_object('text', m.text, 'fromStaff', m.from_staff, 'at', m.at) ORDER BY m.at) FROM support.messages m WHERE m.ticket_id = t.id))), '[]') FROM support.tickets t WHERE t.user_id = $1`,
		"declarations.json":    `SELECT coalesce(jsonb_agg(jsonb_build_object('listingId', listing_id, 'version', version, 'typedName', typed_name, 'signedAt', signed_at, 'sha256', sha256)), '[]') FROM declaration.signatures WHERE publisher_id = $1`,
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, q := range files {
		var raw []byte
		if err := s.d.Pool.QueryRow(ctx, q, userID).Scan(&raw); err != nil {
			return err
		}
		f, err := zw.Create(name)
		if err != nil {
			return err
		}
		var pretty bytes.Buffer
		if json.Indent(&pretty, raw, "", "  ") == nil {
			raw = pretty.Bytes()
		}
		if _, err := f.Write(raw); err != nil {
			return err
		}
	}
	readme, _ := zw.Create("README.txt")
	_, _ = readme.Write([]byte("Your BricksMela data, prepared " + s.d.Now().UTC().Format(time.RFC1123) + ".\nEach file is JSON. Contact support from the app with any question.\n"))
	if err := zw.Close(); err != nil {
		return err
	}
	key := "exports/" + userID + "/" + job.Args.ExportID + ".zip"
	if err := s.d.Objects.Put(ctx, s.d.Cfg.R2PrivateBucket, key, "application/zip", buf.Bytes()); err != nil {
		return err
	}
	link, err := s.d.Objects.PresignGet(s.d.Cfg.R2PrivateBucket, key, 7*24*time.Hour)
	if err != nil {
		return err
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE privacy.data_exports SET status = 'ready', object_key = $2, ready_at = $3 WHERE id = $1`,
			job.Args.ExportID, key, s.d.Now()); err != nil {
			return err
		}
		return notify.EmailTx(ctx, s.d, tx, notify.EmailArgs{To: user.Email, Name: user.FullName, Subject: "Your BricksMela data is ready",
			Text: "Hello,\n\nYour data is ready to download for 7 days:\n" + link + "\n\nIf you did not ask for this, please contact support from the app."})
	})
}
