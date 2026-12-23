package payments

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// send makes one JSON call and decodes a 2xx answer into out. A non-2xx
// answer is a ProviderError holding the status only.
func send(ctx context.Context, client *http.Client, method, u string, headers func(*http.Request), body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	headers(req)
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &ProviderError{Status: res.StatusCode}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

func hmacHex(secret, msg string) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(msg))
	return m.Sum(nil)
}

func hexEqual(want []byte, signature string) bool {
	got, err := hex.DecodeString(signature)
	return err == nil && hmac.Equal(want, got)
}

// Razorpay

// Razorpay is the Razorpay adapter: orders, subscriptions (UPI Autopay, card
// and e-mandate), refunds and webhooks.
type Razorpay struct {
	KeyID         string
	KeySecret     string
	WebhookSecret string
	BaseURL       string // default https://api.razorpay.com/v1
	Client        *http.Client
}

var _ Gateway = (*Razorpay)(nil)

func (r *Razorpay) Name() string { return "razorpay" }

func (r *Razorpay) Capabilities() Capabilities {
	return Capabilities{OneTime: true, Recurring: true, Refunds: true, PartialRefunds: true, NeedsPlanRef: true}
}

func (r *Razorpay) Configured() bool { return r.KeyID != "" && r.KeySecret != "" }

func (r *Razorpay) call(ctx context.Context, method, path string, body, out any) error {
	if !r.Configured() {
		return ErrNotConfigured
	}
	base := r.BaseURL
	if base == "" {
		base = "https://api.razorpay.com/v1"
	}
	err := send(ctx, r.Client, method, base+path, func(req *http.Request) { req.SetBasicAuth(r.KeyID, r.KeySecret) }, body, out)
	if _, isProvider := err.(*ProviderError); err != nil && !isProvider {
		return fmt.Errorf("razorpay: %w", err)
	}
	return err
}

// rzpPayment is Razorpay's payment entity.
type rzpPayment struct {
	ID             string `json:"id"`
	OrderID        string `json:"order_id"`
	SubscriptionID string `json:"subscription_id"`
	Amount         int64  `json:"amount"`
	Currency       string `json:"currency"`
	Status         string `json:"status"` // created, authorized, captured, refunded, failed
}

// neutral reads a Razorpay payment in the server's own terms. Only a
// captured payment is money taken. An authorised one is a hold on the
// buyer's money that Razorpay returns if it is never captured, so it stays
// pending until the capture is reported (the account captures payments
// automatically, see deploy/OPERATIONS.md).
func (p rzpPayment) neutral() Payment {
	status := Pending
	switch p.Status {
	case "captured":
		status = Paid
	case "failed":
		status = Failed
	}
	return Payment{ID: p.ID, OrderRef: p.OrderID, SubscriptionRef: p.SubscriptionID, AmountPaise: p.Amount, Currency: p.Currency, Status: status}
}

func (r *Razorpay) CreateOrder(ctx context.Context, in OrderRequest) (Checkout, error) {
	var out struct {
		ID string `json:"id"`
	}
	err := r.call(ctx, http.MethodPost, "/orders", map[string]any{
		"amount": in.AmountPaise, "currency": "INR", "receipt": in.Reference, "notes": in.Notes,
	}, &out)
	if err != nil {
		return Checkout{}, err
	}
	return Checkout{Gateway: r.Name(), OrderRef: out.ID, PublicKey: r.KeyID}, nil
}

// CreateSubscription starts a subscription on a Razorpay plan; the first
// charge is taken at checkout.
func (r *Razorpay) CreateSubscription(ctx context.Context, in SubscriptionRequest) (Checkout, error) {
	var out struct {
		ID string `json:"id"`
	}
	err := r.call(ctx, http.MethodPost, "/subscriptions", map[string]any{
		"plan_id": in.PlanRef, "total_count": 120, "customer_notify": 1, "notes": in.Notes,
	}, &out)
	if err != nil {
		return Checkout{}, err
	}
	return Checkout{Gateway: r.Name(), SubscriptionRef: out.ID, PublicKey: r.KeyID}, nil
}

func (r *Razorpay) CancelSubscription(ctx context.Context, ref string) error {
	return r.call(ctx, http.MethodPost, "/subscriptions/"+url.PathEscape(ref)+"/cancel", map[string]any{"cancel_at_cycle_end": 1}, nil)
}

// Confirm checks the checkout signature (HMAC-SHA256 with the key secret of
// "order_id|payment_id", or "payment_id|subscription_id"), then reads the
// payment from Razorpay, the source of truth.
func (r *Razorpay) Confirm(ctx context.Context, c Checkout, p Proof) ([]Payment, error) {
	if p.PaymentID == "" || p.Signature == "" {
		return nil, nil
	}
	if !r.verifyCheckout(c, p) {
		return nil, ErrBadSignature
	}
	var pay rzpPayment
	if err := r.call(ctx, http.MethodGet, "/payments/"+url.PathEscape(p.PaymentID), nil, &pay); err != nil {
		return nil, err
	}
	out := pay.neutral()
	// The payment entity does not name the subscription; the signature has
	// just proved this payment belongs to it.
	if c.SubscriptionRef != "" {
		out.SubscriptionRef = c.SubscriptionRef
	}
	return []Payment{out}, nil
}

func (r *Razorpay) verifyCheckout(c Checkout, p Proof) bool {
	if r.KeySecret == "" {
		return false
	}
	msg := c.OrderRef + "|" + p.PaymentID
	if c.SubscriptionRef != "" {
		msg = p.PaymentID + "|" + c.SubscriptionRef
	} else if c.OrderRef == "" {
		return false
	}
	return hexEqual(hmacHex(r.KeySecret, msg), p.Signature)
}

func (r *Razorpay) OrderPayments(ctx context.Context, orderRef string) ([]Payment, error) {
	var out struct {
		Items []rzpPayment `json:"items"`
	}
	if err := r.call(ctx, http.MethodGet, "/orders/"+url.PathEscape(orderRef)+"/payments", nil, &out); err != nil {
		return nil, err
	}
	pays := make([]Payment, len(out.Items))
	for i, p := range out.Items {
		pays[i] = p.neutral()
	}
	return pays, nil
}

// Refund refunds a payment. Razorpay does not de-duplicate refunds, so the
// payment's refunds are read first: one with this reference as its receipt
// means the refund was already made (a retry after a lost answer).
func (r *Razorpay) Refund(ctx context.Context, in RefundRequest) (string, error) {
	if in.Reference == "" || len(in.Reference) > 40 {
		return "", fmt.Errorf("razorpay: refund reference must be 1-40 characters")
	}
	var done struct {
		Items []struct {
			ID      string `json:"id"`
			Receipt string `json:"receipt"`
		} `json:"items"`
	}
	if err := r.call(ctx, http.MethodGet, "/payments/"+url.PathEscape(in.PaymentID)+"/refunds?count=100", nil, &done); err != nil {
		return "", err
	}
	for _, x := range done.Items {
		if x.Receipt == in.Reference {
			return x.ID, nil
		}
	}
	var out struct {
		ID string `json:"id"`
	}
	err := r.call(ctx, http.MethodPost, "/payments/"+url.PathEscape(in.PaymentID)+"/refund",
		map[string]any{"amount": in.AmountPaise, "receipt": in.Reference, "speed": "normal"}, &out)
	return out.ID, err
}

type rzpEvent struct {
	Event   string `json:"event"`
	Payload struct {
		Payment struct {
			Entity rzpPayment `json:"entity"`
		} `json:"payment"`
		Subscription struct {
			Entity struct {
				ID string `json:"id"`
			} `json:"entity"`
		} `json:"subscription"`
		Refund struct {
			Entity struct {
				ID        string `json:"id"`
				PaymentID string `json:"payment_id"`
			} `json:"entity"`
		} `json:"refund"`
	} `json:"payload"`
	CreatedAt int64 `json:"created_at"`
}

// Webhook checks X-Razorpay-Signature (HMAC-SHA256 of the raw body with the
// webhook secret) and translates the event.
func (r *Razorpay) Webhook(h http.Header, body []byte) (Event, error) {
	if r.WebhookSecret == "" || !hexEqual(hmacHex(r.WebhookSecret, string(body)), h.Get("X-Razorpay-Signature")) {
		return Event{}, ErrBadSignature
	}
	var ev rzpEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		return Event{}, err
	}
	pl := ev.Payload
	out := Event{ID: h.Get("X-Razorpay-Event-Id"), Payment: pl.Payment.Entity.neutral(), SubscriptionRef: pl.Subscription.Entity.ID}
	if out.ID == "" {
		out.ID = ev.Event + ":" + pl.Payment.Entity.ID + ":" + pl.Refund.Entity.ID + ":" + pl.Subscription.Entity.ID
	}
	if ev.CreatedAt > 0 {
		out.At = time.Unix(ev.CreatedAt, 0)
	}
	switch ev.Event {
	case "payment.captured", "payment.authorized", "order.paid", "payment.failed":
		out.Kind = EventPayment
	case "subscription.charged":
		out.Kind = EventSubscriptionCharged
		out.Payment.SubscriptionRef = out.SubscriptionRef
	case "subscription.pending":
		out.Kind = EventRenewalFailed
	case "subscription.halted", "subscription.cancelled", "subscription.completed":
		out.Kind = EventSubscriptionEnded
	case "refund.processed":
		out.Kind, out.RefundedPaymentID = EventRefunded, pl.Refund.Entity.PaymentID
	case "refund.failed":
		out.Kind, out.RefundedPaymentID, out.RefundID = EventRefundNotPaid, pl.Refund.Entity.PaymentID, pl.Refund.Entity.ID
	}
	return out, nil
}
