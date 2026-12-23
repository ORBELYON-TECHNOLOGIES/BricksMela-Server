package payments

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Cashfree is the Cashfree Payments adapter (PG API version 2026-01-01):
// one-time orders, subscriptions (UPI AutoPay and card mandates on an inline
// periodic plan), refunds and webhooks.
type Cashfree struct {
	AppID     string
	SecretKey string // also signs webhooks
	// BaseURL: https://api.cashfree.com/pg (production, the default) or
	// https://sandbox.cashfree.com/pg.
	BaseURL string
	Client  *http.Client
}

var _ Gateway = (*Cashfree)(nil)

const cashfreeVersion = "2026-01-01"

func (c *Cashfree) Name() string { return "cashfree" }

func (c *Cashfree) Capabilities() Capabilities {
	return Capabilities{OneTime: true, Recurring: true, Refunds: true, PartialRefunds: true, NeedsPhone: true}
}

func (c *Cashfree) Configured() bool { return c.AppID != "" && c.SecretKey != "" }

// sandbox reports whether this is Cashfree's test environment.
func (c *Cashfree) sandbox() bool { return strings.Contains(c.BaseURL, "sandbox.cashfree.com") }

func (c *Cashfree) call(ctx context.Context, method, path string, body, out any) error {
	if !c.Configured() {
		return ErrNotConfigured
	}
	base := c.BaseURL
	if base == "" {
		base = "https://api.cashfree.com/pg"
	}
	err := send(ctx, c.Client, method, base+path, func(req *http.Request) {
		req.Header.Set("x-client-id", c.AppID)
		req.Header.Set("x-client-secret", c.SecretKey)
		req.Header.Set("x-api-version", cashfreeVersion)
	}, body, out)
	if _, isProvider := err.(*ProviderError); err != nil && !isProvider {
		return fmt.Errorf("cashfree: %w", err)
	}
	return err
}

// rupees writes paise as Cashfree's decimal rupee amount, exactly.
func rupees(paise int64) json.Number {
	return json.Number(fmt.Sprintf("%d.%02d", paise/100, paise%100))
}

// paise reads a decimal rupee amount without floating-point rounding.
func paise(n json.Number) (int64, error) {
	whole, frac, _ := strings.Cut(string(n), ".")
	if len(frac) > 2 || whole == "" || strings.HasPrefix(whole, "-") {
		return 0, fmt.Errorf("cashfree: amount %q", n)
	}
	r, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, err
	}
	f := int64(0)
	if frac != "" {
		if f, err = strconv.ParseInt((frac + "0")[:2], 10, 64); err != nil {
			return 0, err
		}
	}
	return r*100 + f, nil
}

// cfID reads an ID Cashfree sends as a number or a string.
type cfID string

func (id *cfID) UnmarshalJSON(b []byte) error {
	*id = cfID(strings.Trim(string(b), `"`))
	if *id == "null" {
		*id = ""
	}
	return nil
}

type cfPayment struct {
	ID       cfID        `json:"cf_payment_id"`
	OrderID  string      `json:"order_id"`
	Amount   json.Number `json:"payment_amount"`
	Currency string      `json:"payment_currency"`
	Status   string      `json:"payment_status"` // SUCCESS, FAILED, PENDING, USER_DROPPED, NOT_ATTEMPTED, CANCELLED, VOID
}

func (p cfPayment) neutral(orderRef string) (Payment, error) {
	amount, err := paise(p.Amount)
	if err != nil {
		return Payment{}, err
	}
	status := Pending
	switch p.Status {
	case "SUCCESS":
		status = Paid
	case "FAILED", "USER_DROPPED", "CANCELLED", "VOID":
		status = Failed
	}
	if p.OrderID != "" {
		orderRef = p.OrderID
	}
	return Payment{ID: string(p.ID), OrderRef: orderRef, AmountPaise: amount, Currency: p.Currency, Status: status}, nil
}

// CreateOrder creates a Cashfree order whose ID is the server's order ID; the
// app opens the checkout with the payment session.
func (c *Cashfree) CreateOrder(ctx context.Context, in OrderRequest) (Checkout, error) {
	if in.Customer.Phone == "" {
		return Checkout{}, ErrUnsupported
	}
	var out struct {
		OrderID string `json:"order_id"`
		Session string `json:"payment_session_id"`
	}
	tags := map[string]string{}
	for k, v := range in.Notes {
		tags[k] = v
	}
	err := c.call(ctx, http.MethodPost, "/orders", map[string]any{
		"order_id": in.Reference, "order_amount": rupees(in.AmountPaise), "order_currency": "INR",
		"customer_details": map[string]string{"customer_id": in.Customer.ID, "customer_phone": in.Customer.Phone,
			"customer_email": in.Customer.Email},
		"order_tags": tags,
	}, &out)
	if err != nil {
		return Checkout{}, err
	}
	if out.OrderID == "" || out.Session == "" {
		return Checkout{}, errors.New("cashfree: order without a payment session")
	}
	return Checkout{Gateway: c.Name(), OrderRef: out.OrderID, Session: out.Session, Sandbox: c.sandbox()}, nil
}

// CreateSubscription creates a mandate on an inline periodic plan, with the
// server's order ID as the subscription ID. The first period is paid by the
// mandate's authorisation (its amount is the first payment and is not
// refunded); Cashfree then debits the renewal price every IntervalDays from
// FirstRenewal. eNACH is left out: its authorisation is always zero.
func (c *Cashfree) CreateSubscription(ctx context.Context, in SubscriptionRequest) (Checkout, error) {
	if in.Customer.Phone == "" || in.IntervalDays <= 0 || in.RenewalPaise <= 0 || in.FirstRenewal.IsZero() {
		return Checkout{}, ErrUnsupported
	}
	name := in.PlanName
	if len(name) > 40 {
		name = name[:40]
	}
	var out struct {
		ID      string `json:"subscription_id"`
		Session string `json:"subscription_session_id"`
	}
	err := c.call(ctx, http.MethodPost, "/subscriptions", map[string]any{
		"subscription_id": in.Reference,
		"customer_details": map[string]string{"customer_name": in.Customer.Name, "customer_email": in.Customer.Email,
			"customer_phone": in.Customer.Phone},
		"plan_details": map[string]any{"plan_name": name, "plan_type": "PERIODIC", "plan_currency": "INR",
			"plan_amount": rupees(in.RenewalPaise), "plan_max_amount": rupees(in.RenewalPaise),
			"plan_intervals": in.IntervalDays, "plan_interval_type": "DAY"},
		"authorization_details": map[string]any{"authorization_amount": rupees(in.AmountPaise),
			"authorization_amount_refund": false, "payment_methods": []string{"upi", "card"}},
		"subscription_first_charge_time": in.FirstRenewal.UTC().Format(time.RFC3339),
		"subscription_tags":              in.Notes,
	}, &out)
	if err != nil {
		return Checkout{}, err
	}
	if out.ID == "" || out.Session == "" {
		return Checkout{}, errors.New("cashfree: subscription without a session")
	}
	return Checkout{Gateway: c.Name(), SubscriptionRef: out.ID, Session: out.Session, Sandbox: c.sandbox()}, nil
}

// CancelSubscription cancels the mandate: no further debits.
func (c *Cashfree) CancelSubscription(ctx context.Context, ref string) error {
	return c.call(ctx, http.MethodPost, "/subscriptions/"+url.PathEscape(ref)+"/manage",
		map[string]any{"subscription_id": ref, "action": "CANCEL"}, nil)
}

// Confirm reads the checkout's payments from Cashfree: its checkout returns
// no signed proof, so the server's own read is the only evidence used. For a
// subscription that is the mandate's authorisation payment (the first
// period); renewals arrive by webhook.
func (c *Cashfree) Confirm(ctx context.Context, co Checkout, _ Proof) ([]Payment, error) {
	switch {
	case co.OrderRef != "":
		return c.OrderPayments(ctx, co.OrderRef)
	case co.SubscriptionRef != "":
		items, err := c.subscriptionPayments(ctx, co.SubscriptionRef)
		if err != nil {
			return nil, err
		}
		var out []Payment
		for _, it := range items {
			if it.Type != "AUTH" {
				continue
			}
			p, err := it.neutral(co.SubscriptionRef)
			if err != nil {
				return nil, err
			}
			out = append(out, p)
		}
		return out, nil
	}
	return nil, nil
}

// cfSubPayment is a subscription payment: the authorisation or a charge.
type cfSubPayment struct {
	ID             cfID        `json:"cf_payment_id"`
	MerchantID     string      `json:"payment_id"`
	SubscriptionID string      `json:"subscription_id"`
	Type           string      `json:"payment_type"` // AUTH or CHARGE
	Amount         json.Number `json:"payment_amount"`
	Currency       string      `json:"payment_currency"`
	Status         string      `json:"payment_status"` // INITIALIZED, PENDING, SUCCESS, FAILED, CANCELLED
}

func (p cfSubPayment) neutral(subscriptionRef string) (Payment, error) {
	amount, err := paise(p.Amount)
	if err != nil {
		return Payment{}, err
	}
	status := Pending
	switch p.Status {
	case "SUCCESS":
		status = Paid
	case "FAILED", "CANCELLED":
		status = Failed
	}
	if p.SubscriptionID != "" {
		subscriptionRef = p.SubscriptionID
	}
	currency := p.Currency
	if currency == "" {
		currency = "INR" // subscriptions are INR only; the payments list may omit it
	}
	return Payment{ID: string(p.ID), SubscriptionRef: subscriptionRef, AmountPaise: amount, Currency: currency, Status: status}, nil
}

func (c *Cashfree) subscriptionPayments(ctx context.Context, ref string) ([]cfSubPayment, error) {
	var items []cfSubPayment
	err := c.call(ctx, http.MethodGet, "/subscriptions/"+url.PathEscape(ref)+"/payments", nil, &items)
	return items, err
}

func (c *Cashfree) OrderPayments(ctx context.Context, orderRef string) ([]Payment, error) {
	var items []cfPayment
	if err := c.call(ctx, http.MethodGet, "/orders/"+url.PathEscape(orderRef)+"/payments", nil, &items); err != nil {
		return nil, err
	}
	out := make([]Payment, 0, len(items))
	for _, it := range items {
		p, err := it.neutral(orderRef)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// Refund uses the reference as Cashfree's refund ID, looked up first so a
// retry after a lost answer returns the same refund. A subscription payment
// is refunded through its subscription, by the payment's merchant ID.
func (c *Cashfree) Refund(ctx context.Context, in RefundRequest) (string, error) {
	if in.Reference == "" || len(in.Reference) > 40 || (in.OrderRef == "" && in.SubscriptionRef == "") {
		return "", errors.New("cashfree: refund needs the order or subscription and a 1-40 character reference")
	}
	var out struct {
		ID cfID `json:"cf_refund_id"`
	}
	path := "/orders/" + url.PathEscape(in.OrderRef) + "/refunds"
	body := map[string]any{"refund_amount": rupees(in.AmountPaise), "refund_id": in.Reference, "refund_note": "BricksMela refund"}
	if in.OrderRef == "" {
		path = "/subscriptions/" + url.PathEscape(in.SubscriptionRef) + "/refunds"
	}
	err := c.call(ctx, http.MethodGet, path+"/"+url.PathEscape(in.Reference), nil, &out)
	if err == nil && out.ID != "" {
		return string(out.ID), nil
	}
	var pe *ProviderError
	if err != nil && (!errors.As(err, &pe) || pe.Status != http.StatusNotFound) {
		return "", err
	}
	if in.OrderRef == "" {
		pays, err := c.subscriptionPayments(ctx, in.SubscriptionRef)
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(pays, func(p cfSubPayment) bool { return string(p.ID) == in.PaymentID })
		if i < 0 || pays[i].MerchantID == "" {
			return "", errors.New("cashfree: payment not found in the subscription")
		}
		body["subscription_id"], body["payment_id"], body["cf_payment_id"] = in.SubscriptionRef, pays[i].MerchantID, in.PaymentID
	}
	err = c.call(ctx, http.MethodPost, path, body, &out)
	return string(out.ID), err
}

// Webhook checks x-webhook-signature: base64 HMAC-SHA256, with the secret
// key, of x-webhook-timestamp followed by the raw body.
func (c *Cashfree) Webhook(h http.Header, body []byte) (Event, error) {
	ts, sig := h.Get("x-webhook-timestamp"), h.Get("x-webhook-signature")
	if c.SecretKey == "" || ts == "" || sig == "" {
		return Event{}, ErrBadSignature
	}
	m := hmac.New(sha256.New, []byte(c.SecretKey))
	m.Write([]byte(ts))
	m.Write(body)
	got, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(m.Sum(nil), got) {
		return Event{}, ErrBadSignature
	}
	var ev struct {
		Type string `json:"type"`
		Data struct {
			Order struct {
				ID string `json:"order_id"`
			} `json:"order"`
			Payment cfPayment `json:"payment"`
			Refund  struct {
				ID        cfID   `json:"cf_refund_id"`
				PaymentID cfID   `json:"cf_payment_id"`
				Status    string `json:"refund_status"`
			} `json:"refund"`
			// Subscription events carry the payment or refund at the top of
			// data, and status changes under subscription_details.
			cfSubPayment
			CfRefundID   cfID   `json:"cf_refund_id"`
			RefundStatus string `json:"refund_status"`
			Subscription struct {
				ID     string `json:"subscription_id"`
				Status string `json:"subscription_status"`
			} `json:"subscription_details"`
		} `json:"data"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&ev); err != nil {
		return Event{}, err
	}
	d := ev.Data
	// The refund's status is part of the ID: one refund reports PENDING and
	// later SUCCESS or CANCELLED, and the later event must not be taken for
	// a repeat of the first.
	out := Event{ID: strings.Join([]string{ev.Type, string(d.Payment.ID), string(d.Refund.ID), string(d.ID), string(d.CfRefundID),
		d.Subscription.ID, d.Subscription.Status, d.Status, d.Refund.Status, d.RefundStatus}, ":")}
	if n, err := strconv.ParseInt(ts, 10, 64); err == nil {
		if n > 1e12 { // milliseconds
			out.At = time.UnixMilli(n)
		} else {
			out.At = time.Unix(n, 0)
		}
	}
	switch ev.Type {
	case "PAYMENT_SUCCESS_WEBHOOK", "PAYMENT_FAILED_WEBHOOK", "PAYMENT_USER_DROPPED_WEBHOOK":
		p, err := d.Payment.neutral(d.Order.ID)
		if err != nil {
			return Event{}, err
		}
		out.Kind, out.Payment = EventPayment, p
	case "REFUND_STATUS_WEBHOOK":
		switch d.Refund.Status {
		case "SUCCESS":
			out.Kind, out.RefundedPaymentID = EventRefunded, string(d.Refund.PaymentID)
		case "CANCELLED", "FAILED":
			// Accepted earlier and not paid after all (a refund Cashfree
			// could not fund is cancelled).
			out.Kind, out.RefundedPaymentID, out.RefundID = EventRefundNotPaid, string(d.Refund.PaymentID), string(d.Refund.ID)
		}
	case "SUBSCRIPTION_AUTH_STATUS", "SUBSCRIPTION_PAYMENT_SUCCESS", "SUBSCRIPTION_PAYMENT_FAILED", "SUBSCRIPTION_PAYMENT_CANCELLED":
		p, err := d.cfSubPayment.neutral(d.Subscription.ID)
		if err != nil {
			return Event{}, err
		}
		out.Payment, out.SubscriptionRef = p, p.SubscriptionRef
		switch {
		case d.Type == "AUTH" || p.Status == Paid:
			// The authorisation pays the first period; a charge, a renewal.
			out.Kind = EventSubscriptionCharged
		case p.Status == Failed && ev.Type == "SUBSCRIPTION_PAYMENT_FAILED":
			out.Kind = EventRenewalFailed
		}
	case "SUBSCRIPTION_STATUS_CHANGED":
		switch d.Subscription.Status {
		case "CANCELLED", "CUSTOMER_CANCELLED", "COMPLETED", "EXPIRED", "CARD_EXPIRED", "LINK_EXPIRED":
			out.Kind, out.SubscriptionRef = EventSubscriptionEnded, d.Subscription.ID
		}
	case "SUBSCRIPTION_REFUND_STATUS":
		switch d.RefundStatus {
		case "SUCCESS":
			out.Kind, out.RefundedPaymentID = EventRefunded, string(d.ID)
		case "CANCELLED", "FAILED":
			out.Kind, out.RefundedPaymentID, out.RefundID = EventRefundNotPaid, string(d.ID), string(d.CfRefundID)
		}
	}
	return out, nil
}
