package billing

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/providers/messaging"
)

// InvoiceSendArgs sends one invoice or credit note as a PDF on one channel:
// "email" (always) or "whatsapp" (when switched on, section 4.5).
type InvoiceSendArgs struct {
	Number  string `json:"number"`
	Channel string `json:"channel"`
}

func (InvoiceSendArgs) Kind() string { return "billing.invoiceSend" }
func (InvoiceSendArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 8}
}

// queueInvoiceDelivery adds the delivery jobs inside the transaction that
// issues the invoice, so an invoice is never issued without being sent.
func (s *Service) queueInvoiceDelivery(ctx context.Context, tx pgx.Tx, number string) error {
	if err := s.d.Jobs.InsertTx(ctx, tx, InvoiceSendArgs{Number: number, Channel: "email"}, nil); err != nil {
		return err
	}
	if !s.invoicesOnWhatsApp() {
		return nil
	}
	return s.d.Jobs.InsertTx(ctx, tx, InvoiceSendArgs{Number: number, Channel: "whatsapp"}, nil)
}

func (s *Service) invoicesOnWhatsApp() bool {
	st := s.d.S()
	return st.Bool(settings.FeatureWhatsAppNotices) && st.String(settings.InvoiceWhatsAppTemplate) != "" && s.d.WhatsAppDocs != nil
}

// InvoiceSendWorker delivers invoices. Each channel is marked once sent, so a
// retried job does not send it again; a crash between the send and the mark
// can send one extra copy, never none.
type InvoiceSendWorker struct {
	river.WorkerDefaults[InvoiceSendArgs]
	S *Service
}

func (w *InvoiceSendWorker) Work(ctx context.Context, job *river.Job[InvoiceSendArgs]) error {
	s, a := w.S, job.Args
	var userID string
	var emailed, whatsapped *time.Time
	err := s.d.Pool.QueryRow(ctx, `SELECT user_id::text, emailed_at, whatsapp_sent_at FROM billing.invoices WHERE number = $1`, a.Number).
		Scan(&userID, &emailed, &whatsapped)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	inv, err := scanInvoice(s.d.Pool.QueryRow(ctx, invoiceSelect+` WHERE number = $1`, a.Number))
	if err != nil {
		return err
	}
	var sent bool
	switch {
	case a.Channel == "email" && emailed == nil:
		sent, err = s.emailInvoice(ctx, userID, inv)
	case a.Channel == "whatsapp" && whatsapped == nil:
		sent, err = s.whatsAppInvoice(ctx, userID, inv)
	}
	if err != nil || !sent {
		return err
	}
	column := "emailed_at"
	if a.Channel == "whatsapp" {
		column = "whatsapp_sent_at"
	}
	_, err = s.d.Pool.Exec(ctx, `UPDATE billing.invoices SET `+column+` = $2 WHERE number = $1`, a.Number, s.d.Now())
	return err
}

func invoiceKind(inv *Invoice) string {
	if inv.IsCreditNote {
		return "credit note"
	}
	return "tax invoice"
}

func invoiceFileName(inv *Invoice) string {
	return "BricksMela-" + strings.NewReplacer("/", "-").Replace(inv.Number) + ".pdf"
}

// emailInvoice emails the PDF. A bounced address is marked unreachable (as
// for every email) and nothing is retried.
func (s *Service) emailInvoice(ctx context.Context, userID string, inv *Invoice) (bool, error) {
	var email, name string
	var unreachable *time.Time
	err := s.d.Pool.QueryRow(ctx, `SELECT email, full_name, email_unreachable_at FROM identity.users WHERE id = $1 AND status <> 'deleted'`,
		userID).Scan(&email, &name, &unreachable)
	if errors.Is(err, pgx.ErrNoRows) || unreachable != nil {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	pdf, err := s.invoiceFile(ctx, inv)
	if err != nil {
		return false, err
	}
	kind := invoiceKind(inv)
	text := "Hello " + name + ",\n\nThank you for your payment. Your " + kind + " " + inv.Number + " for " + rupees(inv.totalPaise) +
		" is attached.\n\nYou can also download it any time from Account > Invoices in the BricksMela app."
	if inv.IsCreditNote {
		text = "Hello " + name + ",\n\nYour refund has been approved. Credit note " + inv.Number + " for " + rupees(inv.totalPaise) +
			" is attached.\n\nYou can also download it any time from Account > Invoices in the BricksMela app."
	}
	err = s.d.Mail.Send(ctx, messaging.Email{To: email, ToName: name, Subject: "Your BricksMela " + kind + " " + inv.Number,
		Text: text, HTML: notify.HTML(text),
		Attachments: []messaging.Attachment{{Name: invoiceFileName(inv), MIME: "application/pdf", Data: pdf}}})
	switch {
	case errors.Is(err, messaging.ErrInvalidRecipient):
		_, _ = s.d.Pool.Exec(ctx, `UPDATE identity.users SET email_unreachable_at = $2 WHERE id = $1`, userID, s.d.Now())
		return false, nil
	case errors.Is(err, messaging.ErrNotConfigured):
		slog.WarnContext(ctx, "invoice email not sent: email not configured", "invoice", inv.Number)
		return false, nil
	}
	return err == nil, err
}

// whatsAppInvoice sends the PDF to the user's verified WhatsApp number, when
// invoices on WhatsApp are switched on and the user keeps plan (or, for a
// credit note, refund) notifications on.
func (s *Service) whatsAppInvoice(ctx context.Context, userID string, inv *Invoice) (bool, error) {
	if !s.invoicesOnWhatsApp() {
		return false, nil // switched off since the invoice was issued
	}
	noticeType := "plan"
	if inv.IsCreditNote {
		noticeType = "refunds"
	}
	if on, err := notify.Wants(ctx, s.d, userID, noticeType); err != nil || !on {
		return false, err
	}
	number, err := notify.TextNumber(ctx, s.d, userID, "whatsapp")
	if err != nil || number == "" {
		return false, err
	}
	pdf, err := s.invoiceFile(ctx, inv)
	if err != nil {
		return false, err
	}
	err = s.d.WhatsAppDocs.SendDocument(ctx, "91"+number, s.d.S().String(settings.InvoiceWhatsAppTemplate), []string{inv.Number},
		messaging.Attachment{Name: invoiceFileName(inv), MIME: "application/pdf", Data: pdf})
	if errors.Is(err, messaging.ErrNotConfigured) || errors.Is(err, messaging.ErrInvalidRecipient) {
		return false, nil
	}
	return err == nil, err
}

// invoiceFile is the invoice's PDF: the stored copy, or made and stored now.
func (s *Service) invoiceFile(ctx context.Context, inv *Invoice) ([]byte, error) {
	if inv.pdfKey != nil {
		if pdf, err := s.d.Objects.Get(ctx, s.d.Cfg.R2PrivateBucket, *inv.pdfKey, 5<<20); err == nil {
			return pdf, nil
		}
	}
	_, pdf, err := s.storeInvoicePDF(ctx, inv)
	return pdf, err
}
