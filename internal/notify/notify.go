// Package notify delivers push notifications and emails as background jobs
// (section 21.3: nothing slow in the request). Jobs are added in the same
// transaction as the change they report. Phone numbers never appear in a
// notification (AUTH-11); one-time codes are never put in a job (they are
// sent during the request so no plain code is ever stored).
package notify

import (
	"context"
	"errors"
	"html"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/providers/messaging"
)

// Types are the notification types the user can switch on or off (bm_api
// NotificationType).
var Types = []string{"leads", "listingStatus", "plan", "availability", "reviews", "savedSearch", "support", "refunds"}

// PushArgs is one push to every device of a user.
type PushArgs struct {
	UserID      string            `json:"userId"`
	Type        string            `json:"type"`
	Title       string            `json:"title"`
	Body        string            `json:"body"`
	Data        map[string]string `json:"data,omitempty"`
	Promotional bool              `json:"promotional,omitempty"`
	// RespectQuiet holds the push until quiet hours end (alerts, promotions).
	RespectQuiet bool `json:"respectQuiet,omitempty"`
}

func (PushArgs) Kind() string { return "push" }

// data is what the app receives with the message: the values of the push
// and its type, by which the app chooses the screen a tap opens.
func (a PushArgs) data() map[string]string {
	if a.Type == "" {
		return a.Data
	}
	out := make(map[string]string, len(a.Data)+1)
	maps.Copy(out, a.Data)
	out["type"] = a.Type
	return out
}

func (PushArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueUrgent, MaxAttempts: 5}
}

// EmailArgs is one email.
type EmailArgs struct {
	To      string `json:"to"`
	Name    string `json:"name"`
	Subject string `json:"subject"`
	Text    string `json:"text"`
}

func (EmailArgs) Kind() string { return "email" }

func (EmailArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueUrgent, MaxAttempts: 8}
}

// TextArgs is one WhatsApp or SMS notification (NOTIF-04, code ready): the
// push's text in the approved template for its type on that channel.
type TextArgs struct {
	UserID       string `json:"userId"`
	Channel      string `json:"channel"` // whatsapp, sms
	Type         string `json:"type"`
	Body         string `json:"body"`
	RespectQuiet bool   `json:"respectQuiet,omitempty"`
}

func (TextArgs) Kind() string { return "text" }

func (TextArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueUrgent, MaxAttempts: 8}
}

// PushTx adds a push inside tx, plus the same message by WhatsApp and SMS
// where those switches are on and the type has an approved template.
// Promotional messages never go by WhatsApp or SMS.
func PushTx(ctx context.Context, d *core.Deps, tx pgx.Tx, a PushArgs) error {
	if err := d.Jobs.InsertTx(ctx, tx, a, nil); err != nil {
		return err
	}
	if a.Promotional || a.Type == "" {
		return nil
	}
	st := d.S()
	for _, ch := range []struct{ name, flag string }{
		{"whatsapp", settings.FeatureWhatsAppNotices}, {"sms", settings.FeatureSMSNotices},
	} {
		if !st.Bool(ch.flag) || st.String(settings.TextTemplate(ch.name, a.Type)) == "" {
			continue
		}
		if err := d.Jobs.InsertTx(ctx, tx, TextArgs{UserID: a.UserID, Channel: ch.name, Type: a.Type,
			Body: a.Body, RespectQuiet: a.RespectQuiet}, nil); err != nil {
			return err
		}
	}
	return nil
}

// EmailTx adds an email inside tx.
func EmailTx(ctx context.Context, d *core.Deps, tx pgx.Tx, a EmailArgs) error {
	return d.Jobs.InsertTx(ctx, tx, a, nil)
}

// UserEmailTx emails a user by ID (address looked up inside tx).
func UserEmailTx(ctx context.Context, d *core.Deps, tx pgx.Tx, userID, subject, text string) error {
	var email, name string
	var unreachable *time.Time
	err := tx.QueryRow(ctx, `SELECT email, full_name, email_unreachable_at FROM identity.users
		WHERE id = $1 AND status <> 'deleted'`, userID).Scan(&email, &name, &unreachable)
	if errors.Is(err, pgx.ErrNoRows) || unreachable != nil {
		return nil
	}
	if err != nil {
		return err
	}
	return EmailTx(ctx, d, tx, EmailArgs{To: email, Name: name, Subject: subject, Text: text})
}

// Workers

// PushWorker sends a push to each of the user's devices, honouring their
// preferences, promotional consent and quiet hours.
type PushWorker struct {
	river.WorkerDefaults[PushArgs]
	D *core.Deps
}

func (w *PushWorker) Work(ctx context.Context, job *river.Job[PushArgs]) error {
	a := job.Args
	d := w.D
	var enabled []string
	var promotional bool
	err := d.Pool.QueryRow(ctx, `SELECT enabled, promotional FROM profile.notification_prefs WHERE user_id = $1`, a.UserID).
		Scan(&enabled, &promotional)
	if errors.Is(err, pgx.ErrNoRows) {
		enabled, promotional = Types, false
	} else if err != nil {
		return err
	}
	if a.Promotional && (!promotional || !d.S().Bool(settings.FeaturePromoNotifications)) {
		return nil
	}
	if a.Type != "" && !slices.Contains(enabled, a.Type) {
		return nil
	}
	if a.RespectQuiet {
		if wait := quietWait(d.Now(), d.S()); wait > 0 {
			return river.JobSnooze(wait)
		}
	}
	rows, err := d.Pool.Query(ctx, `SELECT d.session_id, d.push_token FROM profile.devices d
		JOIN identity.sessions s ON s.id = d.session_id
		WHERE d.user_id = $1 AND s.revoked_at IS NULL AND s.expires_at > $2`, a.UserID, d.Now())
	if err != nil {
		return err
	}
	type device struct{ session, token string }
	var devices []device
	for rows.Next() {
		var dv device
		if err := rows.Scan(&dv.session, &dv.token); err != nil {
			rows.Close()
			return err
		}
		devices = append(devices, dv)
	}
	rows.Close()
	// When one device fails the job is tried again, and only for the
	// devices that have not had the message: those that have are noted.
	// Without Redis the note is lost and a device may get it twice, as
	// before; a second copy is better than none.
	sentKey := func(session string) string { return "push:sent:" + strconv.FormatInt(job.ID, 10) + ":" + session }
	var failed error
	var sent []string
	data := a.data()
	for _, dv := range devices {
		if job.Attempt > 1 {
			if _, done, err := d.KV.Get(ctx, sentKey(dv.session)); err == nil && done {
				continue
			}
		}
		err := d.Push.Send(ctx, messaging.Push{Token: dv.token, Title: a.Title, Body: a.Body, Data: data})
		switch {
		case errors.Is(err, messaging.ErrInvalidRecipient):
			// The app was uninstalled or the token rotated: forget it.
			_, _ = d.Pool.Exec(ctx, `DELETE FROM profile.devices WHERE session_id = $1`, dv.session)
		case errors.Is(err, messaging.ErrNotConfigured):
			slog.WarnContext(ctx, "push not configured")
			return nil
		case err != nil:
			failed = err
		default:
			sent = append(sent, dv.session)
		}
	}
	if failed != nil {
		for _, session := range sent {
			_ = d.KV.Set(context.WithoutCancel(ctx), sentKey(session), []byte{1}, pushSentTTL)
		}
	}
	return failed
}

// pushSentTTL outlasts the retries of one push job (five attempts with
// River's back-off take a few minutes).
const pushSentTTL = 6 * time.Hour

// TextWorker sends one WhatsApp or SMS notification to the user's verified
// number (SMS prefers the separate calling number), honouring the same
// per-type preferences and quiet hours as push.
type TextWorker struct {
	river.WorkerDefaults[TextArgs]
	D *core.Deps
}

func (w *TextWorker) Work(ctx context.Context, job *river.Job[TextArgs]) error {
	a := job.Args
	d := w.D
	st := d.S()
	flag, sender := settings.FeatureWhatsAppNotices, d.WhatsAppTexts
	if a.Channel == "sms" {
		flag, sender = settings.FeatureSMSNotices, d.SMSTexts
	}
	template := st.String(settings.TextTemplate(a.Channel, a.Type))
	if !st.Bool(flag) || template == "" || sender == nil {
		return nil // switched off since the job was added: nothing is sent
	}
	if on, err := Wants(ctx, d, a.UserID, a.Type); err != nil || !on {
		return err
	}
	if a.RespectQuiet {
		if wait := quietWait(d.Now(), st); wait > 0 {
			return river.JobSnooze(wait)
		}
	}
	number, err := TextNumber(ctx, d, a.UserID, a.Channel)
	if err != nil || number == "" {
		return err
	}
	err = sender.SendTemplate(ctx, "91"+number, template, []string{a.Body})
	switch {
	case errors.Is(err, messaging.ErrNotConfigured):
		slog.WarnContext(ctx, "text notifications not configured", "channel", a.Channel)
		return nil
	case errors.Is(err, messaging.ErrInvalidRecipient):
		return nil
	}
	return err
}

// Wants reports whether the user keeps a notification type switched on
// (every type is on until they change it).
func Wants(ctx context.Context, d *core.Deps, userID, noticeType string) (bool, error) {
	var enabled []string
	err := d.Pool.QueryRow(ctx, `SELECT enabled FROM profile.notification_prefs WHERE user_id = $1`, userID).Scan(&enabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	return slices.Contains(enabled, noticeType), err
}

// TextNumber is the user's verified 10-digit number for the channel
// ("whatsapp" or "sms"); empty when there is none.
func TextNumber(ctx context.Context, d *core.Deps, userID, channel string) (string, error) {
	var wa, call []byte
	err := d.Pool.QueryRow(ctx, `SELECT n.number_enc, c.number_enc FROM identity.users u
		LEFT JOIN identity.numbers n ON n.user_id = u.id
		LEFT JOIN identity.calling_numbers c ON c.user_id = u.id
		WHERE u.id = $1 AND u.status <> 'deleted'`, userID).Scan(&wa, &call)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if channel == "sms" && call != nil {
		return d.Cipher.Open(call, "call:"+userID)
	}
	if wa == nil {
		return "", nil
	}
	return d.Cipher.Open(wa, "phone:"+userID)
}

// quietWait is how long until quiet hours end (0 outside quiet hours).
func quietWait(now time.Time, s *settings.Snapshot) time.Duration {
	start, end := s.Int(settings.QuietStartMinute), s.Int(settings.QuietEndMinute)
	day := ist.Date(now)
	minute := int(now.Sub(day) / time.Minute)
	inQuiet := false
	if start > end {
		inQuiet = minute >= start || minute < end
	} else {
		inQuiet = minute >= start && minute < end
	}
	if !inQuiet {
		return 0
	}
	until := day.Add(time.Duration(end) * time.Minute)
	if !until.After(now) {
		until = until.AddDate(0, 0, 1)
	}
	return until.Sub(now)
}

// EmailWorker sends one email.
type EmailWorker struct {
	river.WorkerDefaults[EmailArgs]
	D *core.Deps
}

func (w *EmailWorker) Work(ctx context.Context, job *river.Job[EmailArgs]) error {
	a := job.Args
	err := w.D.Mail.Send(ctx, messaging.Email{To: a.To, ToName: a.Name, Subject: a.Subject, Text: a.Text, HTML: HTML(a.Text)})
	switch {
	case errors.Is(err, messaging.ErrInvalidRecipient):
		// Mark the address unreachable so we stop sending (section 24).
		_, _ = w.D.Pool.Exec(ctx, `UPDATE identity.users SET email_unreachable_at = now() WHERE email = $1 AND status <> 'deleted'`, a.To)
		return nil
	case errors.Is(err, messaging.ErrNotConfigured):
		slog.WarnContext(ctx, "email not configured")
		return nil
	}
	return err
}

// HTML turns a plain-text email into simple, safe HTML in the brand's tone.
func HTML(text string) string {
	var b strings.Builder
	b.WriteString(`<div style="font-family:Arial,sans-serif;font-size:15px;line-height:1.6;color:#1b1f3b;max-width:560px">`)
	for _, p := range strings.Split(strings.TrimSpace(text), "\n\n") {
		b.WriteString("<p>" + strings.ReplaceAll(html.EscapeString(p), "\n", "<br>") + "</p>")
	}
	b.WriteString(`<p style="color:#6b6f80;font-size:12px">BricksMela - Powered by ORBELYON TECHNOLOGIES</p></div>`)
	return b.String()
}
