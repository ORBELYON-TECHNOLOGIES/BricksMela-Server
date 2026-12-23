// Package payments holds the payment providers behind one contract.
//
// An online payment gateway (Cashfree now, Razorpay later, an orchestrator
// such as Juspay in future) is an adapter implementing Gateway: it alone
// knows the provider's API, credentials, signatures and response shapes, and
// it speaks only the neutral types below to the rest of the server. Billing
// never names a provider: new payments go to the one active gateway, and each
// order, payment, refund and subscription stays with the gateway that created
// it.
//
// Google Play Billing (Play) is not a gateway: Google is the seller of record
// and the purchase is verified by token, so it keeps its own small adapter.
//
// Amounts are paise; the server decides every amount (section 4.2).
package payments

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

var (
	// ErrNotConfigured means the provider has no credentials in this deployment.
	ErrNotConfigured = errors.New("payments: provider not configured")
	// ErrUnsupported means the gateway cannot do this (see Capabilities).
	ErrUnsupported = errors.New("payments: not supported by this gateway")
	// ErrBadSignature means a checkout proof or webhook was not signed by the
	// provider: it is refused, never retried.
	ErrBadSignature = errors.New("payments: signature not valid")
)

// ProviderError is a non-2xx answer (body not kept: it may hold personal data).
type ProviderError struct{ Status int }

func (e *ProviderError) Error() string { return fmt.Sprintf("payments: provider status %d", e.Status) }

// Permanent reports whether retrying the same call cannot succeed.
func (e *ProviderError) Permanent() bool {
	return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests
}

// Status is a payment's state in the server's own terms.
type Status string

const (
	Paid    Status = "paid"    // money taken (captured)
	Failed  Status = "failed"  // this attempt failed; the buyer may try again
	Pending Status = "pending" // not decided yet
)

// Payment is the provider's record of one payment.
type Payment struct {
	ID              string // the provider's payment ID
	OrderRef        string // the provider order it paid
	SubscriptionRef string // set for subscription payments
	AmountPaise     int64
	Currency        string
	Status          Status
}

// Customer identifies the buyer to providers that need it (never stored by
// the adapter).
type Customer struct {
	ID    string
	Name  string
	Email string
	Phone string // 10 digits, verified; empty when the buyer has none
}

// OrderRequest opens a one-time payment. Reference is the server's order ID,
// sent as the provider's receipt or order ID so both sides can be matched.
type OrderRequest struct {
	Reference   string
	AmountPaise int64
	Customer    Customer
	Notes       map[string]string
}

// SubscriptionRequest opens a recurring mandate (UPI Autopay, card or
// e-mandate). AmountPaise is the first payment, taken now; RenewalPaise is
// debited every IntervalDays from FirstRenewal. PlanRef is the gateway's own
// plan, for gateways whose plans are set up in advance (NeedsPlanRef).
type SubscriptionRequest struct {
	Reference    string
	PlanRef      string
	PlanName     string
	AmountPaise  int64
	RenewalPaise int64
	IntervalDays int
	FirstRenewal time.Time
	Customer     Customer
	Notes        map[string]string
}

// Checkout is what the app needs to open the gateway's payment screen. Only
// public identifiers: secrets never leave the server (PAY-01).
type Checkout struct {
	Gateway         string `json:"gateway"`
	OrderRef        string `json:"orderRef,omitempty"`
	SubscriptionRef string `json:"subscriptionRef,omitempty"`
	PublicKey       string `json:"publicKey,omitempty"`
	Session         string `json:"session,omitempty"` // a payment session token, where the gateway uses one
	// Sandbox tells the app to open the gateway's test checkout.
	Sandbox bool `json:"sandbox,omitempty"`
}

// Proof is what the gateway's payment screen returned to the app. It is only
// evidence: the gateway is always asked (section 4.6).
type Proof struct {
	PaymentID string
	Signature string
}

// RefundRequest refunds part or all of a payment. Reference makes the refund
// idempotent: the same reference never refunds twice, even if the first
// answer was lost. At most 40 characters.
type RefundRequest struct {
	OrderRef        string // the provider order (one-time payments)
	SubscriptionRef string // the subscription (its payments)
	PaymentID       string
	AmountPaise     int64
	Reference       string
}

// EventKind is a webhook's meaning, the same for every gateway.
type EventKind int

const (
	EventIgnored             EventKind = iota
	EventPayment                       // a one-time payment changed state
	EventSubscriptionCharged           // a subscription took a payment (first or renewal)
	EventRenewalFailed                 // a renewal charge failed and will be retried
	EventSubscriptionEnded             // a subscription stopped (cancelled, halted, completed)
	EventRefunded                      // a refund reached the buyer
	EventRefundNotPaid                 // a refund the gateway had accepted was cancelled or failed
)

// Event is a verified webhook in neutral form.
type Event struct {
	ID                string // unique per event, for de-duplication
	Kind              EventKind
	At                time.Time // when the provider created it (zero if unknown)
	Payment           Payment
	SubscriptionRef   string
	RefundedPaymentID string
	RefundID          string // the gateway's ID of the refund an EventRefundNotPaid is about
}

// Capabilities say what a gateway can do, so a payment it cannot complete is
// refused before anything is created.
type Capabilities struct {
	OneTime        bool
	Recurring      bool
	Refunds        bool
	PartialRefunds bool
	NeedsPhone     bool // the gateway refuses payments without the buyer's phone number
	NeedsPlanRef   bool // recurring payments need a plan set up at the gateway first
}

// Gateway is one online payment provider.
type Gateway interface {
	// Name is the stable identifier stored with each order ("razorpay").
	Name() string
	Capabilities() Capabilities
	// Configured reports whether credentials are present.
	Configured() bool
	CreateOrder(ctx context.Context, in OrderRequest) (Checkout, error)
	CreateSubscription(ctx context.Context, in SubscriptionRequest) (Checkout, error)
	// CancelSubscription stops future charges; the paid period continues.
	CancelSubscription(ctx context.Context, ref string) error
	// Confirm checks the app's proof where the gateway signs it and returns
	// the gateway's own record of the checkout's payments. No proof yet:
	// no payments and no error.
	Confirm(ctx context.Context, c Checkout, p Proof) ([]Payment, error)
	// OrderPayments lists the payments against a provider order
	// (reconciliation when no confirmation arrived).
	OrderPayments(ctx context.Context, orderRef string) ([]Payment, error)
	// Refund refunds and returns the provider's refund ID, idempotently by
	// the request's Reference.
	Refund(ctx context.Context, in RefundRequest) (string, error)
	// Webhook verifies a webhook's signature and translates it. A bad
	// signature is ErrBadSignature.
	Webhook(h http.Header, body []byte) (Event, error)
}

// Gateways holds every gateway compiled into the server and names the one
// that takes new payments. There is no fallback: a new payment never goes to
// any other gateway. The others stay registered to serve what they already
// hold (confirmations, renewals, refunds, cancellations).
type Gateways struct {
	active string
	all    map[string]Gateway
}

// NewGateways registers gateways by name, with active taking new payments.
func NewGateways(active string, gs ...Gateway) *Gateways {
	g := &Gateways{active: active, all: map[string]Gateway{}}
	for _, gw := range gs {
		g.all[gw.Name()] = gw
	}
	return g
}

// Active is the gateway for new payments; false when it is not set up.
func (g *Gateways) Active() (Gateway, bool) {
	gw, ok := g.Get(g.active)
	if !ok || !gw.Configured() {
		return nil, false
	}
	return gw, true
}

// Get returns the gateway an existing order, payment, refund or subscription
// belongs to, active or not.
func (g *Gateways) Get(name string) (Gateway, bool) {
	if g == nil {
		return nil, false
	}
	gw, ok := g.all[name]
	return gw, ok
}
