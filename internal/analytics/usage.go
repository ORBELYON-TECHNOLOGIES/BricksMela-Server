package analytics

import (
	"context"
	"time"

	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/providers/kyc"
	"bricksmela/backend/internal/providers/messaging"
)

// Provider usage for the monthly cost dashboard (COST-01): every message or
// request a paid provider accepted, counted where it is sent so no feature
// can forget to count. Counts are buffered like the other counters.

// UsageItems are the counted provider actions.
var UsageItems = []string{"email", "whatsappOtp", "whatsappText", "smsOtp", "smsText", "push", "kyc"}

type usageKey struct {
	day  time.Time
	item string
}

// Usage counts one accepted provider action.
func (r *Recorder) Usage(now time.Time, item string) {
	r.mu.Lock()
	if r.usage == nil {
		r.usage = map[usageKey]int{}
	}
	r.usage[usageKey{ist.Date(now), item}]++
	full := len(r.usage) >= maxBuffered
	r.mu.Unlock()
	if full {
		r.wake()
	}
}

func (r *Recorder) flushUsage(ctx context.Context, usage map[usageKey]int) error {
	if len(usage) == 0 {
		return nil
	}
	var days []time.Time
	var items []string
	var counts []int64
	for k, n := range usage {
		days, items, counts = append(days, k.day), append(items, k.item), append(counts, int64(n))
	}
	_, err := r.pool.Exec(ctx, `INSERT INTO analytics.provider_usage (day, item, count)
		SELECT * FROM unnest($1::date[], $2::text[], $3::bigint[])
		ON CONFLICT (day, item) DO UPDATE SET count = provider_usage.count + excluded.count`, days, items, counts)
	return err
}

// ---------------------------------------------------------------- counting wrappers

type countedMail struct {
	messaging.Mailer
	r   *Recorder
	now func() time.Time
}

func (c countedMail) Send(ctx context.Context, m messaging.Email) error {
	err := c.Mailer.Send(ctx, m)
	if err == nil {
		c.r.Usage(c.now(), "email")
	}
	return err
}

type countedOTP struct {
	messaging.OTPSender
	r    *Recorder
	now  func() time.Time
	item string
}

func (c countedOTP) SendCode(ctx context.Context, e164, code string) error {
	err := c.OTPSender.SendCode(ctx, e164, code)
	if err == nil {
		c.r.Usage(c.now(), c.item)
	}
	return err
}

// countedDoc counts a document template as a WhatsApp utility message: Meta
// prices it the same as any other utility template.
type countedDoc struct {
	messaging.DocumentSender
	r   *Recorder
	now func() time.Time
}

func (c countedDoc) SendDocument(ctx context.Context, e164, template string, params []string, doc messaging.Attachment) error {
	err := c.DocumentSender.SendDocument(ctx, e164, template, params, doc)
	if err == nil {
		c.r.Usage(c.now(), "whatsappText")
	}
	return err
}

type countedText struct {
	messaging.TextSender
	r    *Recorder
	now  func() time.Time
	item string
}

func (c countedText) SendTemplate(ctx context.Context, e164, template string, params []string) error {
	err := c.TextSender.SendTemplate(ctx, e164, template, params)
	if err == nil {
		c.r.Usage(c.now(), c.item)
	}
	return err
}

type countedPush struct {
	messaging.Pusher
	r   *Recorder
	now func() time.Time
}

func (c countedPush) Send(ctx context.Context, p messaging.Push) error {
	err := c.Pusher.Send(ctx, p)
	if err == nil {
		c.r.Usage(c.now(), "push")
	}
	return err
}

type countedKYC struct {
	kyc.Provider
	r   *Recorder
	now func() time.Time
}

// Start is the billed request (one per verification attempt).
func (c countedKYC) Start(ctx context.Context, redirectURL string) (kyc.Request, error) {
	req, err := c.Provider.Start(ctx, redirectURL)
	if err == nil {
		c.r.Usage(c.now(), "kyc")
	}
	return req, err
}

// Providers are the paid providers to wrap; nil ones stay nil.
type Providers struct {
	Mail          *messaging.Mailer
	WhatsApp      *messaging.OTPSender
	SMS           *messaging.OTPSender
	WhatsAppTexts *messaging.TextSender
	WhatsAppDocs  *messaging.DocumentSender
	SMSTexts      *messaging.TextSender
	Push          *messaging.Pusher
	KYC           *kyc.Provider
}

// Count wraps each provider so its accepted sends are counted.
func (r *Recorder) Count(p Providers, now func() time.Time) {
	if p.Mail != nil && *p.Mail != nil {
		*p.Mail = countedMail{*p.Mail, r, now}
	}
	if p.WhatsApp != nil && *p.WhatsApp != nil {
		*p.WhatsApp = countedOTP{*p.WhatsApp, r, now, "whatsappOtp"}
	}
	if p.SMS != nil && *p.SMS != nil {
		*p.SMS = countedOTP{*p.SMS, r, now, "smsOtp"}
	}
	if p.WhatsAppTexts != nil && *p.WhatsAppTexts != nil {
		*p.WhatsAppTexts = countedText{*p.WhatsAppTexts, r, now, "whatsappText"}
	}
	if p.WhatsAppDocs != nil && *p.WhatsAppDocs != nil {
		*p.WhatsAppDocs = countedDoc{*p.WhatsAppDocs, r, now}
	}
	if p.SMSTexts != nil && *p.SMSTexts != nil {
		*p.SMSTexts = countedText{*p.SMSTexts, r, now, "smsText"}
	}
	if p.Push != nil && *p.Push != nil {
		*p.Push = countedPush{*p.Push, r, now}
	}
	if p.KYC != nil && *p.KYC != nil {
		*p.KYC = countedKYC{*p.KYC, r, now}
	}
}
