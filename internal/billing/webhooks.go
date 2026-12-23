package billing

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/internal/providers/jwt"
	"bricksmela/backend/internal/providers/payments"
)

// A webhook event is recorded only after it was processed (de-duplication
// and replay protection, SEC-09). Recording it first would lose the event
// for good if the process stopped, or the database failed, between the record
// and the work: the provider's retry would be answered "already seen".
// Processing is idempotent (unique payment references, row locks, per-day
// notice marks), so an event handled twice changes nothing the second time.

// seen reports whether a webhook event was already processed.
func (s *Service) seen(ctx context.Context, provider, eventID string) (bool, error) {
	var ok bool
	err := s.d.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing.webhook_events WHERE provider = $1 AND event_id = $2)`,
		provider, eventID).Scan(&ok)
	return ok, err
}

// markSeen records a processed webhook event.
func (s *Service) markSeen(ctx context.Context, provider, eventID string) error {
	_, err := s.d.Pool.Exec(ctx, `INSERT INTO billing.webhook_events (provider, event_id, received_at) VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING`, provider, eventID, s.d.Now())
	return err
}

// GatewayWebhook handles a signed webhook from an online payment gateway.
// The adapter verifies the signature and translates the event; processing is
// idempotent, and a failure answers 500 so the gateway retries.
func (s *Service) GatewayWebhook(ctx context.Context, name string, h http.Header, body []byte) error {
	gw, ok := s.d.Gateways.Get(name)
	if !ok {
		return apperr.New(apperr.NotFound) // not counted: the name is the caller's text
	}
	outcome, err := s.gatewayWebhook(ctx, gw, name, h, body)
	s.Counts.Webhooks.Inc(name, outcome)
	return err
}

// gatewayWebhook handles the webhook and names what became of it.
func (s *Service) gatewayWebhook(ctx context.Context, gw payments.Gateway, name string, h http.Header, body []byte) (outcome string, err error) {
	ev, err := gw.Webhook(h, body)
	if errors.Is(err, payments.ErrBadSignature) {
		return "badSignature", apperr.New(apperr.Unauthorized)
	}
	if err != nil {
		return "badRequest", apperr.New(apperr.BadRequest)
	}
	// Only a signed event spends the limit: unsigned requests cannot use it
	// up and hold back the gateway's own. A Redis outage never refuses a
	// payment event (the gateway would retry, but the buyer would wait).
	if err := s.d.LimitKey(ctx, "webhook:"+name, 3000, time.Minute); err != nil && !kv.IsDown(err) {
		return "rateLimited", err
	}
	// Replay protection: signed events older than a day are ignored.
	if !ev.At.IsZero() && s.d.Now().Sub(ev.At) > 24*time.Hour {
		return "stale", nil
	}
	if ev.Kind == payments.EventIgnored || ev.ID == "" {
		return "ignored", nil
	}
	done, err := s.seen(ctx, name, ev.ID)
	if err != nil {
		return "failed", err
	}
	if done {
		return "duplicate", nil
	}
	if err := s.gatewayEvent(ctx, name, ev); err != nil {
		return "failed", err
	}
	if err := s.markSeen(ctx, name, ev.ID); err != nil {
		return "failed", err
	}
	return "processed", nil
}

func (s *Service) gatewayEvent(ctx context.Context, gateway string, ev payments.Event) error {
	switch ev.Kind {
	case payments.EventPayment:
		if ev.Payment.OrderRef == "" {
			return nil
		}
		var orderID string
		err := s.d.Pool.QueryRow(ctx, `SELECT id::text FROM billing.orders WHERE gateway = $1 AND provider_order_id = $2`,
			gateway, ev.Payment.OrderRef).Scan(&orderID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return s.applyPayment(ctx, orderID, gateway, ev.Payment)
	case payments.EventSubscriptionCharged:
		return s.subscriptionCharged(ctx, gateway, ev.SubscriptionRef, ev.Payment)
	case payments.EventRenewalFailed:
		return s.renewalFailed(ctx, ev.SubscriptionRef)
	case payments.EventSubscriptionEnded:
		_, err := s.d.Pool.Exec(ctx, `UPDATE billing.entitlements SET auto_renew = false, renewal_price_paise = NULL, updated_at = $2
			WHERE subscription_id = $1`, ev.SubscriptionRef, s.d.Now())
		return err
	case payments.EventRefunded:
		_, err := s.d.Pool.Exec(ctx, `UPDATE billing.payments SET status = 'refunded' WHERE provider = $1 AND provider_payment_id = $2
			AND status IN ('refundPending', 'duplicateReview')`, gateway, ev.RefundedPaymentID)
		return err
	case payments.EventRefundNotPaid:
		return s.refundNotPaid(ctx, gateway, ev.RefundID, ev.RefundedPaymentID)
	}
	return nil
}

// subscriptionCharged settles the first charge of a subscription, or renews:
// a renewal (or a successful retry after a failed one) extends the plan, or
// resumes it from now if it had ended (section 4.3).
func (s *Service) subscriptionCharged(ctx context.Context, gateway, subscriptionID string, pay payments.Payment) error {
	if subscriptionID == "" || pay.ID == "" {
		return nil
	}
	first, err := s.scanOrder(s.d.Pool.QueryRow(ctx, orderSelect+` WHERE o.gateway = $1 AND o.provider_subscription_id = $2`,
		gateway, subscriptionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	pay.SubscriptionRef = subscriptionID
	if first.State == "pending" || first.State == "failed" {
		return s.applyPayment(ctx, first.ID, gateway, pay)
	}
	if pay.Status != payments.Paid {
		return nil
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing.payments WHERE provider = $1 AND provider_payment_id = $2)`,
			gateway, pay.ID).Scan(&exists); err != nil || exists {
			return err
		}
		// The renewal is its own order at the price the user agreed to (BR-09).
		now := s.d.Now()
		id := ids.New()
		_, err := tx.Exec(ctx, `INSERT INTO billing.orders (id, user_id, plan_code, audience, price_version, plan_days, base_paise, shown_paise,
				discount_paise, gst_paise, gst_rate_bp, total_paise, extra_days, channel, auto_renew, state, billing_pincode, buyer_gstin,
				idempotency_key, created_at, updated_at, gateway, checkout)
			SELECT $1, user_id, plan_code, audience, price_version, plan_days, base_paise, shown_paise, 0, gst_paise, gst_rate_bp,
				base_paise + gst_paise, 0, channel, true, 'pending', billing_pincode, buyer_gstin, $2, $3, $3, gateway,
				jsonb_build_object('gateway', gateway, 'subscriptionRef', $5::text)
			FROM billing.orders WHERE id = $4`, id, "renewal:"+pay.ID, now, first.ID, subscriptionID)
		if err != nil {
			return err
		}
		renewal, err := s.lockOrder(ctx, tx, id)
		if err != nil {
			return err
		}
		renewal.subscriptionRef = &subscriptionID
		if pay.Currency != "INR" {
			return s.toReconciliation(ctx, tx, renewal, "renewal amount does not match")
		}
		// The debit renews a plan only while its mandate is still the
		// plan's. A mandate replaced by a later purchase, or left running
		// after a refund or a closed account, was to be cancelled and the
		// cancellation has not reached the gateway yet: its debit buys
		// nothing. The payment is held for its refund and the mandate is
		// cancelled again.
		current, err := s.mandateCurrent(ctx, tx, renewal.userID, renewal.audience, subscriptionID)
		if err != nil {
			return err
		}
		if !current {
			if err := s.d.Jobs.InsertTx(ctx, tx, CancelSubscriptionArgs{SubscriptionID: subscriptionID, Gateway: gateway}, nil); err != nil {
				return err
			}
			return s.hold(ctx, tx, renewal, gateway, pay.ID, pay.AmountPaise, "debited by a mandate that is no longer the plan's")
		}
		if pay.AmountPaise != renewal.Breakdown.Total() {
			return s.hold(ctx, tx, renewal, gateway, pay.ID, pay.AmountPaise, "renewal amount does not match")
		}
		return s.fulfil(ctx, tx, renewal, gateway, pay.ID, pay.AmountPaise)
	})
}

// mandateCurrent reports whether a mandate is the one the user's plan is
// renewed by. It takes the lock a grant takes, so a purchase settled at the
// same moment is seen either wholly or not at all.
func (s *Service) mandateCurrent(ctx context.Context, tx pgx.Tx, userID, audience, subscriptionID string) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "entitlement:"+userID+":"+audience); err != nil {
		return false, err
	}
	var current bool
	err := tx.QueryRow(ctx, `SELECT coalesce(subscription_id = $3, false) AND (auto_renew OR status <> 'ended')
		FROM billing.entitlements WHERE user_id = $1 AND audience = $2 FOR UPDATE`, userID, audience, subscriptionID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return current, err
}

// Google Play notifications

type playNotification struct {
	PackageName              string `json:"packageName"`
	SubscriptionNotification *struct {
		NotificationType int    `json:"notificationType"`
		PurchaseToken    string `json:"purchaseToken"`
		SubscriptionID   string `json:"subscriptionId"`
	} `json:"subscriptionNotification"`
	OneTimeProductNotification *struct {
		NotificationType int    `json:"notificationType"`
		PurchaseToken    string `json:"purchaseToken"`
		SKU              string `json:"sku"`
	} `json:"oneTimeProductNotification"`
	VoidedPurchaseNotification *struct {
		PurchaseToken string `json:"purchaseToken"`
		OrderID       string `json:"orderId"`
	} `json:"voidedPurchaseNotification"`
}

// PlayWebhook handles Google Play real-time developer notifications pushed
// by Pub/Sub with an OIDC token (verified here). Purchases are always
// re-verified with the Play Developer API, never trusted from the message.
func (s *Service) PlayWebhook(ctx context.Context, bearer string, body []byte, verifier *jwt.Verifier) error {
	if s.d.Cfg.PlayRTDNAudience == "" || verifier == nil {
		return apperr.New(apperr.Unavailable)
	}
	outcome, err := s.playWebhook(ctx, bearer, body, verifier)
	s.Counts.Webhooks.Inc("googlePlay", outcome)
	return err
}

// playWebhook handles the notification and names what became of it.
func (s *Service) playWebhook(ctx context.Context, bearer string, body []byte, verifier *jwt.Verifier) (outcome string, err error) {
	c, err := verifier.Verify(ctx, bearer)
	if err != nil || !c.HasAudience(s.d.Cfg.PlayRTDNAudience) ||
		(c.Issuer != "https://accounts.google.com" && c.Issuer != "accounts.google.com") {
		return "badSignature", apperr.New(apperr.Unauthorized)
	}
	if email, _ := c.Raw["email"].(string); s.d.Cfg.PlayRTDNServiceAccount != "" && email != s.d.Cfg.PlayRTDNServiceAccount {
		return "badSignature", apperr.New(apperr.Unauthorized)
	}
	var push struct {
		Message struct {
			Data      string `json:"data"`
			MessageID string `json:"messageId"`
		} `json:"message"`
	}
	if err := json.Unmarshal(body, &push); err != nil {
		return "badRequest", apperr.New(apperr.BadRequest)
	}
	raw, err := base64.StdEncoding.DecodeString(push.Message.Data)
	if err != nil {
		return "badRequest", apperr.New(apperr.BadRequest)
	}
	var n playNotification
	if err := json.Unmarshal(raw, &n); err != nil || n.PackageName != s.d.Cfg.PlayPackageName {
		return "ignored", nil
	}
	done, err := s.seen(ctx, "googlePlay", push.Message.MessageID)
	if err != nil {
		return "failed", err
	}
	if done {
		return "duplicate", nil
	}
	if err := s.playEvent(ctx, n); err != nil {
		return "failed", err
	}
	if err := s.markSeen(ctx, "googlePlay", push.Message.MessageID); err != nil {
		return "failed", err
	}
	return "processed", nil
}

func (s *Service) playEvent(ctx context.Context, n playNotification) error {
	switch {
	case n.OneTimeProductNotification != nil && n.OneTimeProductNotification.NotificationType == 1:
		return s.playByToken(ctx, n.OneTimeProductNotification.PurchaseToken)
	case n.SubscriptionNotification != nil:
		sub := n.SubscriptionNotification
		switch sub.NotificationType {
		case 1, 2, 4, 7: // recovered, renewed, purchased, restarted
			return s.playRenewal(ctx, sub.PurchaseToken)
		case 3: // cancelled: the current period continues
			_, err := s.d.Pool.Exec(ctx, `UPDATE billing.entitlements e SET auto_renew = false, renewal_price_paise = NULL, updated_at = $2
				FROM billing.orders o WHERE o.provider_order_id = $1 AND e.user_id = o.user_id AND e.source_order_id = o.id`, "play:"+sub.PurchaseToken, s.d.Now())
			return err
		case 12: // revoked (refunded): access ends now
			return s.endByToken(ctx, sub.PurchaseToken)
		case 13: // expired: the plan already ends on its last day; it was not refunded
			_, err := s.d.Pool.Exec(ctx, `UPDATE billing.entitlements e SET auto_renew = false, renewal_price_paise = NULL, updated_at = $2
				FROM billing.orders o WHERE o.provider_order_id = $1 AND e.user_id = o.user_id AND e.source_order_id = o.id`, "play:"+sub.PurchaseToken, s.d.Now())
			return err
		}
	case n.VoidedPurchaseNotification != nil:
		return s.endByToken(ctx, n.VoidedPurchaseNotification.PurchaseToken)
	}
	return nil
}

func (s *Service) playByToken(ctx context.Context, token string) error {
	var orderID string
	err := s.d.Pool.QueryRow(ctx, `SELECT id::text FROM billing.orders WHERE provider_order_id = $1`, "play:"+token).Scan(&orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the app's confirmation will bring the order
	}
	if err != nil {
		return err
	}
	return s.applyPlayPurchase(ctx, orderID, token)
}

// playRenewal extends a Google Play subscription to the expiry Google reports.
func (s *Service) playRenewal(ctx context.Context, token string) error {
	o, err := s.scanOrder(s.d.Pool.QueryRow(ctx, orderSelect+` WHERE o.provider_order_id = $1`, "play:"+token))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if o.State == "pending" {
		return s.applyPlayPurchase(ctx, o.ID, token)
	}
	pp, err := s.d.Play.VerifySubscription(ctx, token)
	if err != nil {
		return err
	}
	if !pp.Purchased || pp.ExpiryTime.IsZero() {
		return nil
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var ends *time.Time
		var status string
		err := tx.QueryRow(ctx, `SELECT status, ends_at FROM billing.entitlements WHERE user_id = $1 AND audience = $2 FOR UPDATE`,
			o.userID, o.audience).Scan(&status, &ends)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		newEnd := playPaidUntil(pp.ExpiryTime)
		if ends != nil && !newEnd.After(*ends) {
			return nil
		}
		now := s.d.Now()
		if _, err := tx.Exec(ctx, `UPDATE billing.entitlements SET status = 'active', ends_at = $3, starts_at = coalesce(starts_at, $4),
			auto_renew = $5, updated_at = $4 WHERE user_id = $1 AND audience = $2`, o.userID, o.audience, newEnd, now, pp.AutoRenewing); err != nil {
			return err
		}
		if status == "ended" && o.audience == "publisher" && s.Hooks.Restored != nil {
			return s.Hooks.Restored(ctx, tx, o.userID)
		}
		return nil
	})
}

// endByToken ends the entitlement bought with a refunded, revoked or voided
// purchase (section 4.6).
func (s *Service) endByToken(ctx context.Context, token string) error {
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		o, err := s.scanOrder(tx.QueryRow(ctx, orderSelect+` WHERE o.provider_order_id = $1 FOR UPDATE`, "play:"+token))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		now := s.d.Now()
		if _, err := tx.Exec(ctx, `UPDATE billing.orders SET state = 'refunded', updated_at = $2 WHERE id = $1`, o.ID, now); err != nil {
			return err
		}
		if err := s.event(ctx, tx, o.ID, "refunded", "Google Play refund or revocation"); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE billing.entitlements SET status = 'ended', auto_renew = false, ends_at = least(coalesce(ends_at, $3), $3), updated_at = $3
			WHERE user_id = $1 AND audience = $2 AND source_order_id = $4`, o.userID, o.audience, now, o.ID)
		if err == nil && o.audience == "publisher" && s.Hooks.Ended != nil {
			err = s.Hooks.Ended(ctx, tx, o.userID, false)
		}
		return err
	})
}

// HTTP

// Mount registers the billing routes. playVerifier checks the sender of
// Google Play's notifications.
func (s *Service) Mount(r chi.Router, playVerifier *jwt.Verifier) {
	r.Get("/plans", httpx.H(s.handlePlans))
	r.Post("/promo/validate", httpx.H(s.handleQuote))
	r.Post("/orders", httpx.H(s.handleCreateOrder))
	r.Post("/orders/{id}/confirm", httpx.H(s.handleConfirm))
	r.Get("/me/subscriptions", httpx.H(s.handleSubscription))
	r.Patch("/me/subscriptions", httpx.H(s.handleAutoRenew))
	r.Get("/me/invoices", httpx.H(s.handleInvoices))
	r.Post("/me/invoices/pdf", httpx.H(s.handleInvoicePDF))
	r.Post("/me/listings/{id}/boost", httpx.H(s.handleBoost))
	// One signed endpoint per gateway: /webhooks/razorpay, /webhooks/cashfree.
	r.Post("/webhooks/{gateway}", httpx.H(s.handleGatewayWebhook))
	r.Post("/webhooks/google-play", httpx.H(func(w http.ResponseWriter, r *http.Request) error {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			return apperr.New(apperr.BadRequest)
		}
		bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if err := s.PlayWebhook(r.Context(), bearer, body, playVerifier); err != nil {
			return err
		}
		return httpx.NoContent(w)
	}))
}

const appCheckHeader = "X-Firebase-AppCheck"

func (s *Service) handlePlans(w http.ResponseWriter, r *http.Request) error {
	items, err := s.Plans(r.Context(), r.URL.Query().Get("audience"))
	if err != nil {
		return err
	}
	httpx.Public(w, 5*time.Minute)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

func (s *Service) handleQuote(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		PlanCode  string  `json:"planCode"`
		PromoCode *string `json:"promoCode"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	b, err := s.Quote(r.Context(), p, in.PlanCode, in.PromoCode)
	if err != nil {
		return err
	}
	return httpx.OK(w, b)
}

func (s *Service) handleCreateOrder(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	key, err := httpx.IdempotencyKey(r)
	if err != nil {
		return err
	}
	var in CheckoutRequest
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	in.ListingID = nil // boosts use their own endpoint
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	o, err := s.CreateOrder(r.Context(), p, key, in)
	if err != nil {
		return err
	}
	return httpx.OK(w, o)
}

func (s *Service) handleBoost(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.RequireRole(r.Context(), "owner", "broker")
	if err != nil {
		return err
	}
	key, err := httpx.IdempotencyKey(r)
	if err != nil {
		return err
	}
	var in CheckoutRequest
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	id := chi.URLParam(r, "id")
	in.ListingID = &id
	in.AutoRenew = false
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	o, err := s.CreateOrder(r.Context(), p, key, in)
	if err != nil {
		return err
	}
	return httpx.OK(w, o)
}

func (s *Service) handleConfirm(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in Proof
	if err := httpx.DecodeOptional(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	o, err := s.Confirm(r.Context(), p, chi.URLParam(r, "id"), in)
	if err != nil {
		return err
	}
	return httpx.OK(w, o)
}

func (s *Service) handleSubscription(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	ent, err := s.Entitlement(r.Context(), p, r.URL.Query().Get("audience"))
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"entitlement": ent})
}

func (s *Service) handleAutoRenew(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Audience  string `json:"audience"`
		AutoRenew bool   `json:"autoRenew"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	ent, err := s.SetAutoRenew(r.Context(), p, in.Audience, in.AutoRenew)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"entitlement": ent})
}

func (s *Service) handleInvoices(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	items, err := s.Invoices(r.Context(), p)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]any{"items": items})
}

func (s *Service) handleInvoicePDF(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Number string `json:"number"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "invoicePdf", 20); err != nil {
		return err
	}
	url, err := s.InvoicePDF(r.Context(), p.UserID, in.Number)
	if err != nil {
		return err
	}
	return httpx.OK(w, map[string]string{"url": url})
}

func (s *Service) handleGatewayWebhook(w http.ResponseWriter, r *http.Request) error {
	name := chi.URLParam(r, "gateway")
	if _, ok := s.d.Gateways.Get(name); !ok {
		return apperr.New(apperr.NotFound)
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil {
		return apperr.New(apperr.BadRequest)
	}
	if err := s.GatewayWebhook(r.Context(), name, r.Header, body); err != nil {
		if apperr.As(err) == nil {
			slog.ErrorContext(r.Context(), "payment webhook failed", "gateway", name, "err", err)
		}
		return err
	}
	return httpx.NoContent(w)
}

// renewalFailed tells the user that an auto-renew charge failed and is being
// retried (BR-15): the gateway retries (Razorpay: for up to 3 days) and reports
// each failed attempt; the user hears once a day, by push and email. A
// successful retry arrives as subscription.charged and resumes the plan.
func (s *Service) renewalFailed(ctx context.Context, subscriptionID string) error {
	if subscriptionID == "" {
		return nil
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var userID, audience string
		err := tx.QueryRow(ctx, `SELECT user_id::text, audience FROM billing.entitlements WHERE subscription_id = $1`, subscriptionID).
			Scan(&userID, &audience)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Once per IST day, marked in the same transaction as the notice, so
		// a retried webhook neither repeats it nor loses it (REL-01).
		tag, err := tx.Exec(ctx, `UPDATE billing.entitlements SET renewal_notice_on = $3
			WHERE user_id = $1 AND audience = $2 AND renewal_notice_on IS DISTINCT FROM $3`, userID, audience, ist.Date(s.d.Now()))
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		plan := "tenant plan"
		if audience == "publisher" {
			plan = "publisher plan"
		}
		body := "We could not renew your " + plan + ". We will try again over the next 3 days; please check your payment method. " +
			"If it still fails, auto-renew stops and the plan ends on its last day."
		if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: userID, Type: "plan", Title: "Renewal payment failed", Body: body}); err != nil {
			return err
		}
		return notify.UserEmailTx(ctx, s.d, tx, userID, "Your BricksMela renewal payment failed",
			"Hello,\n\n"+body+"\n\nThank you for using BricksMela.")
	})
}
