package support

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"html"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/http"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/text"
)

// Email to support@bricksmela.com creates a ticket (SUP-02): Cloudflare
// Email Routing hands the message to an Email Worker, which posts the raw
// message here signed with a shared secret. Sender addresses can be forged,
// so an emailed ticket is never attached to an account: staff answer it by
// email. Nothing is sent back automatically (no backscatter to a forged
// sender).

const maxInboundBytes = 256 << 10

// InboundEmail is what a ticket keeps from an email.
type InboundEmail struct {
	From      string
	Subject   string
	Text      string
	MessageID string
}

// ErrIgnoredEmail marks mail that must not become a ticket: automatic
// replies, bounces and mailing lists.
var ErrIgnoredEmail = errors.New("support: automatic email ignored")

var tagRe = regexp.MustCompile(`(?s)<(script|style)[^>]*>.*?</(script|style)>|<[^>]+>`)

// ParseEmail reads the sender, subject, Message-ID and plain text of a raw
// message (multipart, quoted-printable and base64 included). An HTML-only
// message is reduced to its text.
func ParseEmail(raw []byte) (InboundEmail, error) {
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return InboundEmail{}, err
	}
	h := m.Header
	if auto := strings.ToLower(h.Get("Auto-Submitted")); auto != "" && auto != "no" {
		return InboundEmail{}, ErrIgnoredEmail
	}
	switch strings.ToLower(h.Get("Precedence")) {
	case "bulk", "junk", "list", "auto_reply":
		return InboundEmail{}, ErrIgnoredEmail
	}
	if h.Get("List-Id") != "" || h.Get("X-Autoreply") != "" {
		return InboundEmail{}, ErrIgnoredEmail
	}
	from, err := mail.ParseAddress(h.Get("From"))
	if err != nil {
		return InboundEmail{}, errors.New("support: no valid sender")
	}
	addr, ok := text.Email(from.Address)
	if !ok {
		return InboundEmail{}, errors.New("support: no valid sender")
	}
	local := strings.SplitN(addr, "@", 2)[0]
	if local == "mailer-daemon" || local == "postmaster" || strings.HasPrefix(local, "no-reply") || strings.HasPrefix(local, "noreply") {
		return InboundEmail{}, ErrIgnoredEmail
	}
	dec := new(mime.WordDecoder)
	subject, err := dec.DecodeHeader(h.Get("Subject"))
	if err != nil {
		subject = h.Get("Subject")
	}
	plain, htmlText, err := bodyText(h.Get("Content-Type"), h.Get("Content-Transfer-Encoding"), m.Body, 0)
	if err != nil {
		return InboundEmail{}, err
	}
	body := plain
	if strings.TrimSpace(body) == "" {
		body = html.UnescapeString(tagRe.ReplaceAllString(htmlText, " "))
	}
	return InboundEmail{From: addr, Subject: text.CollapseSpaces(text.Clean(subject)), Text: text.Clean(body),
		MessageID: strings.Trim(strings.TrimSpace(h.Get("Message-Id")), "<>")}, nil
}

// bodyText walks a MIME body and returns its first text/plain and text/html
// parts, decoded. Attachments are skipped.
func bodyText(contentType, encoding string, r io.Reader, depth int) (plain, htmlText string, err error) {
	if depth > 5 {
		return "", "", nil
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = "text/plain"
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(r, params["boundary"])
		for {
			part, err := mr.NextRawPart()
			if errors.Is(err, io.EOF) {
				return plain, htmlText, nil
			}
			if err != nil {
				return plain, htmlText, err
			}
			if d := part.Header.Get("Content-Disposition"); strings.HasPrefix(strings.ToLower(d), "attachment") {
				continue
			}
			p, hText, err := bodyText(part.Header.Get("Content-Type"), part.Header.Get("Content-Transfer-Encoding"), part, depth+1)
			if err != nil {
				return plain, htmlText, err
			}
			if plain == "" {
				plain = p
			}
			if htmlText == "" {
				htmlText = hText
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "quoted-printable":
		r = quotedprintable.NewReader(r)
	case "base64":
		r = newBase64Reader(r)
	}
	b, err := io.ReadAll(io.LimitReader(r, maxInboundBytes))
	if err != nil {
		return "", "", err
	}
	switch mediaType {
	case "text/plain":
		return string(b), "", nil
	case "text/html":
		return "", string(b), nil
	}
	return "", "", nil
}

// CreateEmailTicket stores an emailed message as an email-only ticket. A
// redelivered message (same Message-ID) makes no second ticket.
func (s *Service) CreateEmailTicket(ctx context.Context, e InboundEmail) (string, error) {
	if err := s.d.LimitKey(ctx, "ticket:email:"+e.From, 10, 24*time.Hour); err != nil {
		return "", err
	}
	message := e.Text
	if e.Subject != "" {
		message = "Subject: " + e.Subject + "\n\n" + message
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return "", apperr.Field("message", "The email has no text.")
	}
	if r := []rune(message); len(r) > 2000 {
		message = string(r[:1999]) + "…"
	}
	var messageID *string
	if e.MessageID != "" && len(e.MessageID) <= 255 {
		messageID = &e.MessageID
	}
	id := ids.New()
	now := s.d.Now()
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO support.tickets (id, email, category, status, source, email_message_id, created_at, updated_at)
			VALUES ($1, $2, 'other', 'open', 'email', $3, $4, $4) ON CONFLICT (email_message_id) WHERE email_message_id IS NOT NULL DO NOTHING`,
			id, e.From, messageID, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return tx.QueryRow(ctx, `SELECT id::text FROM support.tickets WHERE email_message_id = $1`, messageID).Scan(&id)
		}
		_, err = tx.Exec(ctx, `INSERT INTO support.messages (ticket_id, text, from_staff, at) VALUES ($1, $2, false, $3)`, id, message, now)
		return err
	})
	return id, err
}

// VerifyInbound checks the Email Worker's signature: HMAC-SHA256 over
// "timestamp.body" with the shared secret, at most 5 minutes old.
func VerifyInbound(secret, timestamp, signature string, body []byte, now time.Time) bool {
	if secret == "" || timestamp == "" || signature == "" {
		return false
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || now.Sub(time.Unix(ts, 0)).Abs() > 5*time.Minute {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "."))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(want), []byte(strings.ToLower(signature)))
}

func (s *Service) handleInboundEmail(w http.ResponseWriter, r *http.Request) error {
	if s.d.Cfg.SupportEmailSecret == "" {
		return apperr.New(apperr.Unavailable)
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxInboundBytes))
	if err != nil {
		return apperr.New(apperr.BadRequest)
	}
	if !VerifyInbound(s.d.Cfg.SupportEmailSecret, r.Header.Get("X-BM-Timestamp"), r.Header.Get("X-BM-Signature"), body, s.d.Now()) {
		return apperr.New(apperr.Unauthorized)
	}
	if err := s.d.LimitKey(r.Context(), "webhook:support-email", 600, time.Hour); err != nil {
		return err
	}
	e, err := ParseEmail(body)
	if errors.Is(err, ErrIgnoredEmail) {
		return httpx.NoContent(w)
	}
	if err != nil {
		slog.WarnContext(r.Context(), "support email not readable", "err", err)
		return apperr.New(apperr.BadRequest)
	}
	id, err := s.CreateEmailTicket(r.Context(), e)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]string{"ticketId": id})
}

// newBase64Reader decodes a base64 body; line breaks are ignored.
func newBase64Reader(r io.Reader) io.Reader { return base64.NewDecoder(base64.StdEncoding, r) }
