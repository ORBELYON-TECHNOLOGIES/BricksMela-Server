package billing

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/identity"
	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/providers/payments"
)

// PublisherHooks are the listing effects of publisher plans, set at wiring.
type PublisherHooks struct {
	Ended    func(ctx context.Context, tx pgx.Tx, userID string, autoRenew bool) error
	Restored func(ctx context.Context, tx pgx.Tx, userID string) error
	HasLive  func(ctx context.Context, tx pgx.Tx, userID string) (bool, error)
}

// Service is the billing module: plans, orders, payments, entitlements,
// invoices and refunds.
type Service struct {
	d     *core.Deps
	ids   *identity.Service
	Ent   *Entitlements
	Hooks PublisherHooks
	// Counts are the money events for /metrics; the zero value counts nothing.
	Counts Counts
}

// New builds the billing module and registers what it does when an account
// is closed.
func New(d *core.Deps, ident *identity.Service, ent *Entitlements) *Service {
	s := &Service{d: d, ids: ident, Ent: ent}
	ident.OnClose(s.closeAccount)
	return s
}

// Plan is a plan with its current price (bm_api planFromJson).
type Plan struct {
	Code          string `json:"code"`
	Audience      string `json:"audience"`
	Days          int    `json:"days"`
	ShownPaise    int64  `json:"shownPaise"`
	PricePaise    int64  `json:"pricePaise"`
	PriceVersion  int    `json:"priceVersion"`
	playProductID string
	razorpayPlan  string
}

const planSelect = `SELECT p.code, p.audience, p.days, pr.shown_paise, pr.price_paise, pr.version, p.play_product_id, p.razorpay_plan_id
	FROM billing.plans p JOIN LATERAL (SELECT * FROM billing.prices WHERE plan_code = p.code AND valid_from <= $1
		ORDER BY version DESC LIMIT 1) pr ON true`

// planRef is the plan's ID at a gateway, for recurring payments ("" if it is
// not set up there). Only Razorpay needs plans set up in advance; Cashfree
// creates the plan with each subscription.
func (p *Plan) planRef(gateway string) string {
	if gateway == "razorpay" {
		return p.razorpayPlan
	}
	return ""
}

func scanPlan(row pgx.Row) (*Plan, error) {
	p := &Plan{}
	err := row.Scan(&p.Code, &p.Audience, &p.Days, &p.ShownPaise, &p.PricePaise, &p.PriceVersion, &p.playProductID, &p.razorpayPlan)
	return p, err
}

// Plans lists active plans for an audience at their current versioned price.
func (s *Service) Plans(ctx context.Context, audience string) ([]*Plan, error) {
	if audience != "tenant" && audience != "publisher" {
		return nil, apperr.Field("audience", "Choose tenant or publisher.")
	}
	rows, err := s.d.Pool.Query(ctx, planSelect+` WHERE p.audience = $2 AND p.active ORDER BY p.days`, s.d.Now(), audience)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Plan{}
	for rows.Next() {
		p, err := scanPlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Service) plan(ctx context.Context, q db.Querier, code string) (*Plan, error) {
	p, err := scanPlan(q.QueryRow(ctx, planSelect+` WHERE p.code = $2 AND p.active`, s.d.Now(), code))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.Field("planCode", "Unknown plan.")
	}
	return p, err
}

// Breakdown is a server-computed price (bm_api breakdownFromJson).
type Breakdown struct {
	BasePaise          int64   `json:"basePaise"`
	DiscountPaise      int64   `json:"discountPaise"`
	GSTPaise           int64   `json:"gstPaise"`
	GSTRateBasisPoints int     `json:"gstRateBasisPoints"`
	ShownTotalPaise    int64   `json:"shownTotalPaise"`
	Days               int     `json:"days"`
	ExtraDays          int     `json:"extraDays"`
	PromoCode          *string `json:"promoCode"`
}

// Total is what the buyer pays.
func (b Breakdown) Total() int64 { return b.BasePaise - b.DiscountPaise + b.GSTPaise }

// GST on taxable paise at basis points, rounded to the nearest paisa:
// 50 + 9 = 59; 100 + 18 = 118 (BR-18).
//
// Money is whole paise and is never held in floating point: the product is
// formed and divided as whole numbers.
func GST(taxable int64, bp int) int64 {
	return roundDiv(taxable*int64(bp), 10000)
}

// roundDiv is n / d to the nearest whole number, a half rounding away from
// zero, in whole-number arithmetic (d > 0).
func roundDiv(n, d int64) int64 {
	if n < 0 {
		return -((-n + d/2) / d)
	}
	return (n + d/2) / d
}

// Split is CGST + SGST in the registered state (the odd paisa to CGST),
// IGST otherwise.
func Split(gst int64, sameState bool) (cgst, sgst, igst int64) {
	if !sameState {
		return 0, 0, gst
	}
	sgst = gst / 2
	return gst - sgst, sgst, 0
}

type promo struct {
	code   string
	kind   string
	value  int
	minPay int64
}

// validatePromo applies every rule of section 4.4; any failure is PROMO_INVALID.
func (s *Service) validatePromo(ctx context.Context, q db.Querier, raw string, p *Plan, userID, role, pincode string) (*promo, error) {
	if err := s.d.Feature(settings.FeaturePromoCodes); err != nil {
		return nil, apperr.New(apperr.PromoInvalid)
	}
	code, ok := text.PromoCode(raw)
	if !ok {
		return nil, apperr.New(apperr.PromoInvalid)
	}
	var pr promo
	var starts, ends *time.Time
	var total, perUser *int
	var first, paused bool
	var used int
	var plans, roles, pins []string
	err := q.QueryRow(ctx, `SELECT code, kind, value, starts_at, ends_at, total_limit, per_user_limit, first_purchase_only,
			min_payable_paise, plan_codes, roles, city_pincode_prefixes, paused, used
		FROM billing.promo_codes WHERE code = $1`, code).
		Scan(&pr.code, &pr.kind, &pr.value, &starts, &ends, &total, &perUser, &first, &pr.minPay, &plans, &roles, &pins, &paused, &used)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.PromoInvalid)
	}
	if err != nil {
		return nil, err
	}
	now := s.d.Now()
	invalid := paused ||
		(starts != nil && now.Before(*starts)) || (ends != nil && !now.Before(*ends)) ||
		(total != nil && used >= *total) ||
		(len(plans) > 0 && !contains(plans, p.Code)) ||
		(len(roles) > 0 && !contains(roles, role)) ||
		p.PricePaise < pr.minPay
	if !invalid && len(pins) > 0 {
		match := false
		for _, pre := range pins {
			if pincode != "" && strings.HasPrefix(pincode, pre) {
				match = true
			}
		}
		invalid = !match
	}
	if !invalid && perUser != nil {
		var n int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM billing.redemptions WHERE promo_code = $1 AND user_id = $2`, code, userID).Scan(&n); err != nil {
			return nil, err
		}
		invalid = n >= *perUser
	}
	if !invalid && first {
		var n int
		if err := q.QueryRow(ctx, `SELECT count(*) FROM billing.orders WHERE user_id = $1 AND state = 'success'`, userID).Scan(&n); err != nil {
			return nil, err
		}
		invalid = n > 0
	}
	if invalid {
		return nil, apperr.New(apperr.PromoInvalid)
	}
	return &pr, nil
}

// quote prices a plan with an optional promo: GST after the discount; the
// struck-through reference price includes GST too (section 4).
func (s *Service) quote(p *Plan, pr *promo) Breakdown {
	bp := s.d.S().Int(settings.GSTRateBP)
	b := Breakdown{BasePaise: p.PricePaise, GSTRateBasisPoints: bp, Days: p.Days,
		ShownTotalPaise: p.ShownPaise + GST(p.ShownPaise, bp)}
	if pr != nil {
		switch pr.kind {
		case "percentOff":
			b.DiscountPaise = roundDiv(p.PricePaise*int64(min(max(pr.value, 0), 100)), 100)
		case "flatOff":
			b.DiscountPaise = min(int64(pr.value), p.PricePaise)
		case "extraDays":
			b.ExtraDays = pr.value
		case "freeTrial":
			b.DiscountPaise = p.PricePaise
			if pr.value > 0 {
				b.Days = pr.value
			}
		}
		if b.DiscountPaise > 0 || b.ExtraDays > 0 || pr.kind == "freeTrial" {
			c := pr.code
			b.PromoCode = &c
		}
	}
	b.GSTPaise = GST(b.BasePaise-b.DiscountPaise, bp)
	return b
}

func audienceAllowed(role, audience string) bool {
	switch audience {
	case "tenant":
		return role == "tenant"
	case "publisher":
		return role == "owner" || role == "broker" || role == "tenant"
	}
	return false
}

// Quote checks a promo code and returns the price with GST (POST /promo/validate).
func (s *Service) Quote(ctx context.Context, p auth.Principal, planCode string, promoCode *string) (Breakdown, error) {
	plan, err := s.plan(ctx, s.d.Pool, planCode)
	if err != nil {
		return Breakdown{}, err
	}
	if !audienceAllowed(p.Role, plan.Audience) {
		return Breakdown{}, apperr.New(apperr.Forbidden)
	}
	var pr *promo
	if promoCode != nil && strings.TrimSpace(*promoCode) != "" {
		if err := s.d.Limit(ctx, "promo", 20); err != nil {
			return Breakdown{}, err
		}
		if pr, err = s.validatePromo(ctx, s.d.Pool, *promoCode, plan, p.UserID, p.Role, ""); err != nil {
			return Breakdown{}, err
		}
	}
	return s.quote(plan, pr), nil
}

// Orders

// Order is a purchase attempt (bm_api orderFromJson).
type Order struct {
	ID        string    `json:"id"`
	Plan      *Plan     `json:"plan"`
	Breakdown Breakdown `json:"breakdown"`
	// Channel is "online" (a payment gateway) or "googlePlay".
	Channel   string    `json:"channel"`
	AutoRenew bool      `json:"autoRenew"`
	State     string    `json:"state"`
	CreatedAt time.Time `json:"createdAt"`
	// Gateway takes the payment ("razorpay", "cashfree", "googlePlay"); none
	// for a free order. Checkout is what the app opens for an online payment.
	Gateway  *string            `json:"gateway"`
	Checkout *payments.Checkout `json:"checkout"`
	// The Razorpay fields repeat Checkout for app builds made before it.
	RazorpayOrderID        *string `json:"razorpayOrderId"`
	RazorpayKeyID          *string `json:"razorpayKeyId"`
	RazorpaySubscriptionID *string `json:"razorpaySubscriptionId"`
	PlayProductID          *string `json:"playProductId"`

	userID    string
	audience  string
	listingID *string
	fulfilled bool
	// The provider's order and subscription (provider_order_id,
	// provider_subscription_id): payments are matched against these.
	providerOrderID *string
	subscriptionRef *string
}

// subscription is the gateway subscription the order's payment belongs to:
// the one it created, or for a renewal the one that charged it.
func (o *Order) subscription() string {
	if o.subscriptionRef != nil {
		return *o.subscriptionRef
	}
	if o.Checkout != nil {
		return o.Checkout.SubscriptionRef
	}
	return ""
}

// legacy fills the Razorpay fields older app builds read.
func (o *Order) legacy() {
	o.RazorpayOrderID, o.RazorpayKeyID, o.RazorpaySubscriptionID = nil, nil, nil
	if c := o.Checkout; c != nil && c.Gateway == "razorpay" {
		o.RazorpayOrderID, o.RazorpayKeyID, o.RazorpaySubscriptionID = nonEmpty(c.OrderRef), nonEmpty(c.PublicKey), nonEmpty(c.SubscriptionRef)
	}
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

const orderSelect = `SELECT o.id::text, o.user_id::text, o.plan_code, o.audience, o.price_version, o.plan_days, o.base_paise, o.shown_paise,
	o.discount_paise, o.gst_paise, o.gst_rate_bp, o.extra_days, o.promo_code, o.channel, o.auto_renew, o.state, o.created_at,
	o.provider_order_id, o.provider_subscription_id, o.play_product_id, o.listing_id::text, o.fulfilled_at IS NOT NULL,
	o.gateway, o.checkout
	FROM billing.orders o`

func (s *Service) scanOrder(row pgx.Row) (*Order, error) {
	o := &Order{Plan: &Plan{}}
	var shown int64
	var checkout []byte
	err := row.Scan(&o.ID, &o.userID, &o.Plan.Code, &o.audience, &o.Plan.PriceVersion, &o.Plan.Days, &o.Breakdown.BasePaise, &shown,
		&o.Breakdown.DiscountPaise, &o.Breakdown.GSTPaise, &o.Breakdown.GSTRateBasisPoints, &o.Breakdown.ExtraDays, &o.Breakdown.PromoCode,
		&o.Channel, &o.AutoRenew, &o.State, &o.CreatedAt, &o.providerOrderID, &o.subscriptionRef, &o.PlayProductID,
		&o.listingID, &o.fulfilled, &o.Gateway, &checkout)
	if err != nil {
		return nil, err
	}
	o.Plan.Audience, o.Plan.PricePaise, o.Plan.ShownPaise = o.audience, o.Breakdown.BasePaise, shown
	o.Breakdown.Days = o.Plan.Days
	o.Breakdown.ShownTotalPaise = shown + GST(shown, o.Breakdown.GSTRateBasisPoints)
	if len(checkout) > 0 {
		var c payments.Checkout
		if json.Unmarshal(checkout, &c) == nil {
			// Orders from before checkouts were stored have no public key.
			if c.Gateway == "razorpay" && c.PublicKey == "" {
				c.PublicKey = s.d.Cfg.RazorpayKeyID
			}
			o.Checkout = &c
		}
	}
	o.legacy()
	return o, nil
}

// CheckoutRequest is the checkout form; no amount is ever sent by the app.
type CheckoutRequest struct {
	PlanCode string `json:"planCode"`
	// Channel is "online" or "googlePlay" ("razorpay" from older app builds).
	Channel string `json:"channel"`
	// Gateways are the payment screens this app build can open; the server
	// never picks one it cannot.
	Gateways       []string `json:"gateways"`
	AutoRenew      bool     `json:"autoRenew"`
	BillingPincode *string  `json:"billingPincode"`
	PromoCode      *string  `json:"promoCode"`
	GSTIN          *string  `json:"gstin"`
	ListingID      *string  `json:"listingId"`
}

// appGateways are the payment screens of app builds that do not list them:
// builds made before Cashfree, which open Razorpay only.
var appGateways = []string{"razorpay"}

// CreateOrder makes an order and, for a paid online checkout, the order or
// subscription at the active gateway. Retrying with the same
// Idempotency-Key returns the same order.
func (s *Service) CreateOrder(ctx context.Context, p auth.Principal, key string, in CheckoutRequest) (*Order, error) {
	hash, err := httpx.RequestHash(in)
	if err != nil {
		return nil, err
	}
	if existing, err := s.orderByKey(ctx, p.UserID, key, hash); err == nil {
		return existing, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err := s.ids.RequireActive(ctx, p.UserID); err != nil {
		return nil, err
	}
	if err := s.d.Limit(ctx, "order", 10); err != nil {
		return nil, err
	}
	plan, err := s.plan(ctx, s.d.Pool, in.PlanCode)
	if err != nil {
		return nil, err
	}
	if err := s.checkBuyer(ctx, p, plan, in.ListingID); err != nil {
		return nil, err
	}
	switch in.Channel {
	case "razorpay":
		in.Channel, in.Gateways = "online", appGateways
	case "online":
		if in.Gateways == nil {
			in.Gateways = appGateways
		}
	case "googlePlay":
	default:
		return nil, apperr.Field("channel", "Choose Google Play or online payment.")
	}
	pincode, gstin, err := billingDetails(in)
	if err != nil {
		return nil, err
	}
	pr, err := s.checkoutPromo(ctx, p, plan, in, pincode)
	if err != nil {
		return nil, err
	}
	if err := channelAvailable(plan, in); err != nil {
		return nil, err
	}
	b := s.quote(plan, pr)
	o := &Order{ID: ids.New(), Plan: plan, Breakdown: b, Channel: in.Channel, AutoRenew: in.AutoRenew && plan.Audience != "boost",
		State: "pending", CreatedAt: s.d.Now(), userID: p.UserID, audience: plan.Audience, listingID: in.ListingID}
	if in.Channel == "googlePlay" {
		pid, gw := plan.playProductID, "googlePlay"
		o.PlayProductID, o.Gateway = &pid, &gw
	}
	// Provider calls happen before the insert; a failure leaves nothing behind.
	if err := s.openGatewayOrder(ctx, p.UserID, o, in.Gateways); err != nil {
		return nil, err
	}
	err = s.insertOrder(ctx, o, key, hash, pincode, gstin)
	if apperr.Is(err, apperr.Conflict) {
		return s.orderByKey(ctx, p.UserID, key, hash)
	}
	return o, err
}

// orderByKey is the order already made with this key (pgx.ErrNoRows when
// there is none); a key first used for a different request is refused.
func (s *Service) orderByKey(ctx context.Context, userID, key string, hash []byte) (*Order, error) {
	var stored []byte
	if err := s.d.Pool.QueryRow(ctx, `SELECT request_hash FROM billing.orders WHERE user_id = $1 AND idempotency_key = $2`,
		userID, key).Scan(&stored); err != nil {
		return nil, err
	}
	if err := httpx.SameRequest(stored, hash); err != nil {
		return nil, err
	}
	return s.scanOrder(s.d.Pool.QueryRow(ctx, orderSelect+` WHERE o.user_id = $1 AND o.idempotency_key = $2`, userID, key))
}

// checkBuyer applies who may buy the plan: Boost for a publisher's own Live
// listing while Boost is on; tenant plans for tenants; publisher plans for
// owners, brokers and tenants posting roommate listings (section 3).
func (s *Service) checkBuyer(ctx context.Context, p auth.Principal, plan *Plan, listingID *string) error {
	if plan.Audience == "boost" {
		if err := s.d.Feature(settings.FeatureBoost); err != nil {
			return err
		}
		if p.Role != "owner" && p.Role != "broker" {
			return apperr.New(apperr.Forbidden)
		}
		if listingID == nil || !ids.Valid(*listingID) {
			return apperr.Field("listingId", "Choose a live listing to boost.")
		}
		var ok bool
		if err := s.d.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM listing.listings WHERE id = $1 AND publisher_id = $2
			AND status IN ('live', 'liveNotConfirmed'))`, *listingID, p.UserID).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return apperr.Field("listingId", "Only a live listing can be boosted.")
		}
		return nil
	}
	if !audienceAllowed(p.Role, plan.Audience) {
		return apperr.Msg(apperr.Forbidden, "This plan is not for your account type.")
	}
	if p.Role == "tenant" && plan.Audience == "publisher" {
		// A tenant's publisher plan is only for roommate listings: while those
		// are switched off it could not be used.
		return s.d.Feature(settings.FeatureRoommateListings)
	}
	return nil
}

// billingDetails checks the optional billing PIN code and GSTIN (B2B).
func billingDetails(in CheckoutRequest) (string, *string, error) {
	pincode := ""
	if in.BillingPincode != nil {
		pincode = strings.TrimSpace(*in.BillingPincode)
		if !text.Pincode(pincode) {
			return "", nil, apperr.Field("billingPincode", "Enter a valid PIN code.")
		}
	}
	if in.GSTIN == nil || strings.TrimSpace(*in.GSTIN) == "" {
		return pincode, nil, nil
	}
	g, ok := text.GSTIN(*in.GSTIN)
	if !ok {
		return "", nil, apperr.Field("gstin", "Enter a valid GSTIN.")
	}
	return pincode, &g, nil
}

// checkoutPromo validates a promo code: online one-time payments only
// (section 4.4).
func (s *Service) checkoutPromo(ctx context.Context, p auth.Principal, plan *Plan, in CheckoutRequest, pincode string) (*promo, error) {
	if in.PromoCode == nil || strings.TrimSpace(*in.PromoCode) == "" {
		return nil, nil
	}
	if in.Channel != "online" {
		return nil, apperr.Msg(apperr.PromoInvalid, "Promo codes work with online payments only.")
	}
	if in.AutoRenew {
		return nil, apperr.Msg(apperr.PromoInvalid, "Promo codes apply to one-time payments.")
	}
	return s.validatePromo(ctx, s.d.Pool, *in.PromoCode, plan, p.UserID, p.Role, pincode)
}

// channelAvailable refuses a channel the plan is not set up for yet.
func channelAvailable(plan *Plan, in CheckoutRequest) error {
	if in.Channel == "googlePlay" && plan.playProductID == "" {
		return apperr.Msg(apperr.Unavailable, "Google Play is not available for this plan yet.")
	}
	return nil
}

// customer is the buyer as gateways that need it see them.
func (s *Service) customer(ctx context.Context, userID string) (payments.Customer, error) {
	c := payments.Customer{ID: userID}
	if err := s.d.Pool.QueryRow(ctx, `SELECT email, full_name FROM identity.users WHERE id = $1`, userID).Scan(&c.Email, &c.Name); err != nil {
		return c, err
	}
	phone, err := notify.TextNumber(ctx, s.d, userID, "whatsapp")
	c.Phone = phone
	return c, err
}

// openGatewayOrder opens a paid online checkout at the active gateway
// (section 23). There is no fallback: if the gateway cannot take the payment
// or does not answer, the buyer is told and nothing is created. For
// auto-renew the first payment is taken now and the gateway debits the same
// price every plan period; when a plan is already active the paid days are
// added after its end (4.1).
func (s *Service) openGatewayOrder(ctx context.Context, userID string, o *Order, accepted []string) error {
	total := o.Breakdown.Total()
	if o.Channel != "online" || total <= 0 {
		return nil
	}
	gw, ok := s.d.Gateways.Active()
	if !ok {
		return apperr.Msg(apperr.Unavailable, "Online payment is not available right now. Please try again later.")
	}
	name, caps := gw.Name(), gw.Capabilities()
	switch {
	case !slices.Contains(accepted, name):
		// This app build cannot open the active gateway's payment screen.
		return apperr.Msg(apperr.Unavailable, "Update the BricksMela app to pay online.")
	case o.AutoRenew && (!caps.Recurring || (caps.NeedsPlanRef && o.Plan.planRef(name) == "")):
		return apperr.Msg(apperr.Unavailable, "Auto-renew is not available for this plan yet.")
	case !o.AutoRenew && !caps.OneTime:
		return apperr.Msg(apperr.Unavailable, "Online payment is not available right now. Please try again later.")
	}
	buyer, err := s.customer(ctx, userID)
	if err != nil {
		return err
	}
	if caps.NeedsPhone && buyer.Phone == "" {
		return apperr.Msg(apperr.NumberNotVerified, "Verify your WhatsApp number to pay online.")
	}
	notes := map[string]string{"orderId": o.ID, "plan": o.Plan.Code}
	var co payments.Checkout
	if o.AutoRenew {
		// The days this order buys are added after a plan that is already
		// running, so the first renewal is due when those days end.
		var runningEnd *time.Time
		// Its own error variable: the gateway's answer below is checked
		// through the one declared outside this block.
		ent, entErr := s.Ent.Get(ctx, s.d.Pool, userID, o.audience)
		if entErr != nil {
			return entErr
		}
		if ent != nil && ent.Status == "active" {
			runningEnd = ent.EndsAt
		}
		co, err = gw.CreateSubscription(ctx, payments.SubscriptionRequest{Reference: o.ID, PlanRef: o.Plan.planRef(name),
			PlanName: "BricksMela " + o.Plan.Code, AmountPaise: total, RenewalPaise: total, IntervalDays: o.Plan.Days,
			FirstRenewal: firstRenewal(s.d.Now(), runningEnd, o.Plan.Days), Customer: buyer, Notes: notes})
	} else {
		co, err = gw.CreateOrder(ctx, payments.OrderRequest{Reference: o.ID, AmountPaise: total, Customer: buyer, Notes: notes})
	}
	if err != nil {
		slog.WarnContext(ctx, "payment gateway did not open the checkout", "gateway", name, "err", err)
		return providerError(err)
	}
	co.Gateway = name
	o.Gateway, o.Checkout = &name, &co
	o.providerOrderID, o.subscriptionRef = nonEmpty(co.OrderRef), nonEmpty(co.SubscriptionRef)
	o.legacy()
	return nil
}

// renewalDebitLatest is the latest time of day (IST) at which a renewal is
// debited on a plan's last day. The plan ends at 11:59:59 pm that day; a
// debit takes time to be confirmed, and one made late in the evening would
// be confirmed after the plan had ended and its listings were paused.
const renewalDebitLatest = 12 * time.Hour

// firstRenewal is when the gateway takes the first renewal debit of a plan
// of the given days bought now: on the last day of the period the purchase
// pays for, at the time of day of the purchase but not after noon. The
// period follows the plan that is already running (runningEnd, nil when
// there is none), as grant adds its days: without that, a buyer with days
// left would be debited for the renewal that many days early, every period.
//
// A publisher's first plan starts when the first listing goes live, which
// is not known here; it is taken to start now, so its renewal can be due
// before the period ends. Its days are added to the plan all the same.
func firstRenewal(now time.Time, runningEnd *time.Time, days int) time.Time {
	end := ist.PlanEnd(now, days)
	if runningEnd != nil && runningEnd.After(now) {
		end = ist.Extend(*runningEnd, days)
	}
	return ist.Date(end).Add(min(now.Sub(ist.Date(now)), renewalDebitLatest)).UTC()
}

// insertOrder stores the pending order. A free trial or a fully discounted
// order needs no payment: it is fulfilled at once, with no tax invoice
// (section 4.4).
func (s *Service) insertOrder(ctx context.Context, o *Order, key string, hash []byte, pincode string, gstin *string) error {
	var billingPin *string
	if pincode != "" {
		billingPin = &pincode
	}
	b, plan := o.Breakdown, o.Plan
	total := b.Total()
	var checkout []byte
	if o.Checkout != nil {
		var err error
		if checkout, err = json.Marshal(o.Checkout); err != nil {
			return err
		}
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO billing.orders (id, user_id, plan_code, audience, price_version, plan_days, base_paise,
				shown_paise, discount_paise, gst_paise, gst_rate_bp, total_paise, extra_days, promo_code, channel, auto_renew, state,
				billing_pincode, buyer_gstin, listing_id, provider_order_id, provider_subscription_id, play_product_id,
				idempotency_key, created_at, updated_at, gateway, checkout, request_hash)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, 'pending', $17, $18, $19, $20, $21, $22, $23,
				$24, $24, $25, $26, $27)`,
			o.ID, o.userID, plan.Code, plan.Audience, plan.PriceVersion, b.Days, b.BasePaise, plan.ShownPaise, b.DiscountPaise,
			b.GSTPaise, b.GSTRateBasisPoints, total, b.ExtraDays, b.PromoCode, o.Channel, o.AutoRenew, billingPin, gstin,
			o.listingID, o.providerOrderID, o.subscriptionRef, o.PlayProductID, key, o.CreatedAt, o.Gateway, checkout, hash)
		if db.UniqueViolation(err, "") {
			return apperr.New(apperr.Conflict)
		}
		if err != nil {
			return err
		}
		note := "created"
		if o.Gateway != nil {
			note += " via " + *o.Gateway
		}
		if err := s.event(ctx, tx, o.ID, "pending", note); err != nil {
			return err
		}
		if total != 0 {
			return nil
		}
		o2, err := s.lockOrder(ctx, tx, o.ID)
		if err != nil {
			return err
		}
		// A free order is fulfilled here: its promo code must still be open
		// now, under the code's lock (parallel requests each passed the
		// check made before this transaction).
		if open, err := s.promoOpen(ctx, tx, o2); err != nil {
			return err
		} else if !open {
			return apperr.New(apperr.PromoInvalid)
		}
		if err := s.fulfil(ctx, tx, o2, "free", "free-"+o.ID, 0); err != nil {
			return err
		}
		o.State = "success"
		return nil
	})
}

func providerError(err error) error {
	if errors.Is(err, payments.ErrNotConfigured) {
		return apperr.New(apperr.Unavailable)
	}
	return apperr.Msg(apperr.Unavailable, "The payment service did not respond. Please try again.")
}

// event records that an order reached a state, and counts it once the
// transaction commits.
func (s *Service) event(ctx context.Context, tx pgx.Tx, orderID, state, note string) error {
	if err := s.note(ctx, tx, orderID, state, note); err != nil {
		return err
	}
	db.AfterCommit(tx, func() { s.Counts.Orders.Inc(orderEvent(state)) })
	return nil
}

// note adds a line to an order's history without a change of state.
func (s *Service) note(ctx context.Context, tx pgx.Tx, orderID, state, note string) error {
	_, err := tx.Exec(ctx, `INSERT INTO billing.order_events (order_id, state, note, at) VALUES ($1, $2, $3, $4)`, orderID, state, note, s.d.Now())
	return err
}

func (s *Service) lockOrder(ctx context.Context, tx pgx.Tx, id string) (*Order, error) {
	if !ids.Valid(id) {
		return nil, apperr.New(apperr.NotFound)
	}
	o, err := s.scanOrder(tx.QueryRow(ctx, orderSelect+` WHERE o.id = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.NotFound)
	}
	return o, err
}

// Proof is the app's evidence of payment; it is verified with the provider,
// never trusted by itself (section 4.6).
type Proof struct {
	PaymentID         *string `json:"paymentId"`
	Signature         *string `json:"signature"`
	PlayPurchaseToken *string `json:"playPurchaseToken"`
	// From app builds made before the gateway checkout.
	RazorpayPaymentID *string `json:"razorpayPaymentId"`
	RazorpaySignature *string `json:"razorpaySignature"`
}

func (p Proof) gateway() payments.Proof {
	out := payments.Proof{PaymentID: deref(p.PaymentID), Signature: deref(p.Signature)}
	if out.PaymentID == "" {
		out.PaymentID, out.Signature = deref(p.RazorpayPaymentID), deref(p.RazorpaySignature)
	}
	return out
}

// Confirm verifies a payment and fulfils the order exactly once. A slow
// provider leaves the order pending; the app checks again and the webhook
// completes it (section 4.2). A failed order is checked too: the buyer may
// have paid on a second try in the same payment screen.
func (s *Service) Confirm(ctx context.Context, p auth.Principal, orderID string, proof Proof) (*Order, error) {
	if err := s.d.Limit(ctx, "confirm", 30); err != nil {
		return nil, err
	}
	o, err := s.scanOrder(s.d.Pool.QueryRow(ctx, orderSelect+` WHERE o.id = $1 AND o.user_id = $2`, orderID, p.UserID))
	if errors.Is(err, pgx.ErrNoRows) || !ids.Valid(orderID) {
		return nil, apperr.New(apperr.NotFound)
	}
	if err != nil {
		return nil, err
	}
	if o.State != "pending" && o.State != "failed" {
		return o, nil
	}
	switch o.Channel {
	case "online":
		gw, ok := s.d.Gateways.Get(deref(o.Gateway))
		if !ok || o.Checkout == nil {
			return o, nil
		}
		pays, err := gw.Confirm(ctx, *o.Checkout, proof.gateway())
		if errors.Is(err, payments.ErrBadSignature) {
			return nil, apperr.Msg(apperr.Validation, "The payment could not be verified.")
		}
		if err != nil {
			return o, nil // still pending; the webhook or a later check completes it
		}
		if err := s.applyPayments(ctx, o.ID, gw.Name(), pays); err != nil {
			return nil, err
		}
	case "googlePlay":
		if proof.PlayPurchaseToken == nil || o.PlayProductID == nil {
			return o, nil
		}
		if err := s.applyPlayPurchase(ctx, o.ID, *proof.PlayPurchaseToken); err != nil {
			return nil, err
		}
	}
	return s.scanOrder(s.d.Pool.QueryRow(ctx, orderSelect+` WHERE o.id = $1`, o.ID))
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// applyPayments records a checkout's payments: every paid one, or, when none
// was paid, the failure.
func (s *Service) applyPayments(ctx context.Context, orderID, gateway string, pays []payments.Payment) error {
	failed := -1
	paid := false
	for i, pay := range pays {
		switch pay.Status {
		case payments.Paid:
			paid = true
			if err := s.applyPayment(ctx, orderID, gateway, pay); err != nil {
				return err
			}
		case payments.Failed:
			failed = i
		}
	}
	if !paid && failed >= 0 {
		return s.applyPayment(ctx, orderID, gateway, pays[failed])
	}
	return nil
}

// applyPayment records a payment the gateway itself reported against an
// order: gateway, amount, currency and provider order (or subscription) must
// all match; the transaction reference is unique, so repeated callbacks never
// fulfil twice. A failure only marks a pending order failed.
func (s *Service) applyPayment(ctx context.Context, orderID, gateway string, pay payments.Payment) error {
	switch pay.Status {
	case payments.Failed:
		return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
			o, err := s.lockOrder(ctx, tx, orderID)
			if err != nil || o.State != "pending" {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE billing.orders SET state = 'failed', updated_at = $2 WHERE id = $1`, o.ID, s.d.Now()); err != nil {
				return err
			}
			return s.event(ctx, tx, o.ID, "failed", "payment failed")
		})
	case payments.Paid:
		return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
			o, err := s.lockOrder(ctx, tx, orderID)
			if err != nil {
				return err
			}
			matches := deref(o.Gateway) == gateway && pay.Currency == "INR" && pay.AmountPaise == o.Breakdown.Total() &&
				((o.providerOrderID != nil && pay.OrderRef == *o.providerOrderID) ||
					(o.subscriptionRef != nil && pay.SubscriptionRef == *o.subscriptionRef))
			if !matches {
				if pay.Currency != "INR" {
					// Not an amount this service can refund by itself.
					return s.toReconciliation(ctx, tx, o, "payment does not match the order")
				}
				return s.hold(ctx, tx, o, gateway, pay.ID, pay.AmountPaise, "payment does not match the order")
			}
			return s.settle(ctx, tx, o, gateway, pay.ID, pay.AmountPaise)
		})
	}
	return nil
}

// applyPlayPurchase verifies a Google Play purchase token and settles it.
func (s *Service) applyPlayPurchase(ctx context.Context, orderID, token string) error {
	o, err := s.scanOrder(s.d.Pool.QueryRow(ctx, orderSelect+` WHERE o.id = $1`, orderID))
	if err != nil {
		return err
	}
	var pp payments.PlayPurchase
	if o.AutoRenew {
		pp, err = s.d.Play.VerifySubscription(ctx, token)
	} else {
		pp, err = s.d.Play.VerifyProduct(ctx, *o.PlayProductID, token)
	}
	if err != nil || !pp.Purchased || pp.OrderID == "" {
		return nil // not (yet) paid: the order stays pending
	}
	// The purchase must have been made for this account (the app passes the
	// order ID as the obfuscated account ID).
	if pp.ObfuscatedAccountID != "" && pp.ObfuscatedAccountID != o.ID && pp.ObfuscatedAccountID != o.userID {
		return apperr.Msg(apperr.Validation, "This purchase belongs to another order.")
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		locked, err := s.lockOrder(ctx, tx, orderID)
		if err != nil {
			return err
		}
		// The purchase token is unique across orders: a token already used
		// for another order never settles this one.
		var usedElsewhere bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing.orders WHERE provider_order_id = $1 AND id <> $2)`,
			"play:"+token, locked.ID).Scan(&usedElsewhere); err != nil {
			return err
		}
		if usedElsewhere {
			return s.toReconciliation(ctx, tx, locked, "purchase token already used by another order")
		}
		// A subscription token is good for the product it was bought for
		// only: a cheaper subscription never settles a dearer plan's order.
		if locked.AutoRenew && pp.ProductID != deref(locked.PlayProductID) {
			return s.toReconciliation(ctx, tx, locked, "purchase is for another product: "+pp.ProductID)
		}
		if _, err := tx.Exec(ctx, `UPDATE billing.orders SET provider_order_id = $2 WHERE id = $1 AND provider_order_id IS NULL`,
			locked.ID, "play:"+token); err != nil {
			return err
		}
		if err := s.settle(ctx, tx, locked, "googlePlay", pp.OrderID, locked.Breakdown.Total()); err != nil {
			return err
		}
		// Google sets the day a subscription is paid up to, and its periods
		// are not always the plan's number of days. Where Google's day is
		// the later one, the plan runs to it, so the plan never ends before
		// the renewal that Google has already timed.
		if locked.AutoRenew && !pp.ExpiryTime.IsZero() {
			if _, err := tx.Exec(ctx, `UPDATE billing.entitlements SET ends_at = $3, updated_at = $4
				WHERE user_id = $1 AND audience = $2 AND source_order_id = $5 AND status = 'active' AND ends_at < $3`,
				locked.userID, locked.audience, playPaidUntil(pp.ExpiryTime), s.d.Now(), locked.ID); err != nil {
				return err
			}
		}
		if pp.Acknowledged {
			return nil
		}
		// Google refunds a purchase that is not acknowledged within three
		// days. The acknowledgement is queued with the settlement (the
		// outbox), so it is sent, and retried until Google accepts it,
		// whatever happens to this request afterwards.
		return s.d.Jobs.InsertTx(ctx, tx, PlayAcknowledgeArgs{OrderID: locked.ID, Token: token}, nil)
	})
}

// settle fulfils a pending order with a verified payment. A second verified
// payment for an already fulfilled order is a genuine double charge: marked
// DUPLICATE_REVIEW and refunded automatically (section 4.6). A confirmation
// more than 24 hours after the attempt goes to reconciliation.
func (s *Service) settle(ctx context.Context, tx pgx.Tx, o *Order, provider, paymentID string, amount int64) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing.payments WHERE provider = $1 AND provider_payment_id = $2)`,
		provider, paymentID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil // the same payment seen again: nothing to do
	}
	if o.fulfilled {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (id, order_id, provider, provider_payment_id, amount_paise, status, created_at)
			VALUES ($1, $2, $3, $4, $5, 'duplicateReview', $6)`, ids.New(), o.ID, provider, paymentID, amount, s.d.Now()); err != nil {
			return err
		}
		if err := s.event(ctx, tx, o.ID, "duplicateReview", "second payment "+paymentID); err != nil {
			return err
		}
		return s.d.Jobs.InsertTx(ctx, tx, DuplicateRefundArgs{OrderID: o.ID, PaymentID: paymentID, Provider: provider, AmountPaise: amount}, nil)
	}
	if s.d.Now().Sub(o.CreatedAt) > 24*time.Hour {
		return s.hold(ctx, tx, o, provider, paymentID, amount, "confirmed after 24 hours")
	}
	// The promo limits were checked when the order was created; several
	// orders opened with one code before any was paid would all pass that
	// check. The discounted payment is not fulfilled past the limit: staff
	// decide (refund), as for any payment that does not match its order.
	if open, err := s.promoOpen(ctx, tx, o); err != nil {
		return err
	} else if !open {
		return s.hold(ctx, tx, o, provider, paymentID, amount, "promo code limit reached before the payment")
	}
	return s.fulfil(ctx, tx, o, provider, paymentID, amount)
}

// promoOpen re-checks the order's promo code limits (in total, per user and
// first purchase only) with the code's row locked, so orders fulfilled at
// the same moment cannot both take the last use. An order without a promo
// code is always open.
func (s *Service) promoOpen(ctx context.Context, tx pgx.Tx, o *Order) (bool, error) {
	if o.Breakdown.PromoCode == nil {
		return true, nil
	}
	var total, perUser *int
	var used int
	var first bool
	err := tx.QueryRow(ctx, `SELECT total_limit, per_user_limit, used, first_purchase_only FROM billing.promo_codes WHERE code = $1 FOR UPDATE`,
		*o.Breakdown.PromoCode).Scan(&total, &perUser, &used, &first)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if total != nil && used >= *total {
		return false, nil
	}
	// A code for a first purchase: another order of this buyer may have
	// been paid since this one was opened with the discount.
	if first {
		var paid int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM billing.orders WHERE user_id = $1 AND state = 'success' AND id <> $2`,
			o.userID, o.ID).Scan(&paid); err != nil {
			return false, err
		}
		if paid > 0 {
			return false, nil
		}
	}
	if perUser != nil {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM billing.redemptions WHERE promo_code = $1 AND user_id = $2`,
			*o.Breakdown.PromoCode, o.userID).Scan(&n); err != nil {
			return false, err
		}
		return n < *perUser, nil
	}
	return true, nil
}

// hold keeps a verified payment that is not applied to its order (it came
// too late, does not match, or the promo code ran out first). The buyer has
// paid and received nothing, so the money must have a way back: the payment
// is recorded, the order goes to reconciliation, and the refund of that
// payment is put in the Finance queue. It is recorded as a payment waiting
// for its refund, exactly like a second payment for one order, and approving
// the refund pays back that payment and closes the order.
//
// The same payment reported again changes nothing.
func (s *Service) hold(ctx context.Context, tx pgx.Tx, o *Order, provider, paymentID string, amount int64, why string) error {
	if paymentID == "" || amount <= 0 {
		return s.toReconciliation(ctx, tx, o, why)
	}
	now := s.d.Now()
	tag, err := tx.Exec(ctx, `INSERT INTO billing.payments (id, order_id, provider, provider_payment_id, amount_paise, status, created_at)
		VALUES ($1, $2, $3, $4, $5, 'duplicateReview', $6) ON CONFLICT (provider, provider_payment_id) DO NOTHING`,
		ids.New(), o.ID, provider, paymentID, amount, now)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	// No ledger line of kind "payment": that kind is money that bought
	// something. As with a second payment, the ledger shows this one when
	// it is refunded.
	note := why + ": payment " + paymentID
	if o.fulfilled {
		// The order was paid for and stays as it is; only this payment is
		// in question.
		if err := s.note(ctx, tx, o.ID, o.State, note); err != nil {
			return err
		}
	} else if err := s.toReconciliation(ctx, tx, o, note); err != nil {
		return err
	}
	queued, err := tx.Exec(ctx, `INSERT INTO billing.refunds (id, order_id, user_id, amount_paise, reason, status, requested_at, updated_at,
			provider_payment_id)
		VALUES ($1, $2, $3, $4, $5, 'due', $6, $6, $7)
		ON CONFLICT (order_id, (coalesce(provider_payment_id, ''))) DO NOTHING`, ids.New(), o.ID, o.userID, amount, note, now, paymentID)
	if err != nil {
		return err
	}
	if queued.RowsAffected() == 1 {
		db.AfterCommit(tx, func() { s.Counts.Refunds.Inc("queued") })
	}
	return nil
}

func (s *Service) toReconciliation(ctx context.Context, tx pgx.Tx, o *Order, note string) error {
	if _, err := tx.Exec(ctx, `UPDATE billing.orders SET state = 'reconciliationRequired', updated_at = $2 WHERE id = $1`, o.ID, s.d.Now()); err != nil {
		return err
	}
	return s.event(ctx, tx, o.ID, "reconciliationRequired", note)
}

// fulfil marks the order paid and grants what it bought, exactly once.
func (s *Service) fulfil(ctx context.Context, tx pgx.Tx, o *Order, provider, paymentID string, amount int64) error {
	if o.fulfilled {
		return nil
	}
	now := s.d.Now()
	if _, err := tx.Exec(ctx, `INSERT INTO billing.payments (id, order_id, provider, provider_payment_id, amount_paise, status, created_at)
		VALUES ($1, $2, $3, $4, $5, 'success', $6)`, ids.New(), o.ID, provider, paymentID, amount, now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE billing.orders SET state = 'success', fulfilled_at = $2, updated_at = $2 WHERE id = $1`, o.ID, now); err != nil {
		return err
	}
	if err := s.event(ctx, tx, o.ID, "success", provider+" "+paymentID); err != nil {
		return err
	}
	if err := s.ledger(ctx, tx, o.ID, "payment", amount, provider+":"+paymentID); err != nil {
		return err
	}
	if o.Breakdown.PromoCode != nil {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.redemptions (promo_code, order_id, user_id, discount_paise, at) VALUES ($1, $2, $3, $4, $5)`,
			*o.Breakdown.PromoCode, o.ID, o.userID, o.Breakdown.DiscountPaise, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE billing.promo_codes SET used = used + 1 WHERE code = $1`, *o.Breakdown.PromoCode); err != nil {
			return err
		}
	}
	o.fulfilled, o.State = true, "success"
	days := o.Plan.Days + o.Breakdown.ExtraDays
	switch o.audience {
	case "boost":
		if err := s.grantBoost(ctx, tx, o, days); err != nil {
			return err
		}
	default:
		if err := s.grant(ctx, tx, o, days); err != nil {
			return err
		}
	}
	// Tax invoice for every paid online order (section 4.5). Google is the
	// seller of record for Google Play purchases.
	if o.Channel == "online" && amount > 0 {
		if err := s.issueInvoice(ctx, tx, o, false, ""); err != nil {
			return err
		}
	}
	title, body := "Payment received", "Your plan is active. Thank you!"
	if o.audience == "publisher" {
		body = "Your publisher plan is ready."
	}
	return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: o.userID, Type: "plan", Title: title, Body: body,
		Data: map[string]string{"orderId": o.ID}})
}

// grant applies a paid plan to the user's entitlement (section 4.1): a
// tenant plan starts now; a publisher plan starts with the first live listing;
// buying while active adds the days after the current end; the last purchase
// decides the end rule.
func (s *Service) grant(ctx context.Context, tx pgx.Tx, o *Order, days int) error {
	now := s.d.Now()
	// One grant at a time per user and audience. A row lock is not enough: a
	// first plan has no row yet, and two orders fulfilled together would each
	// start a new period, the second overwriting the first (one paid period
	// lost).
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "entitlement:"+o.userID+":"+o.audience); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM billing.entitlements WHERE user_id = $1 AND audience = $2 FOR UPDATE`, o.userID, o.audience); err != nil {
		return err
	}
	ent, err := s.Ent.Get(ctx, tx, o.userID, o.audience)
	if err != nil {
		return err
	}
	// The last purchase decides how the plan ends, so a mandate this order
	// did not bring is cancelled at its gateway: replaced by a new mandate,
	// it would debit the buyer a second time every period; left behind by a
	// one-time purchase, it would keep debiting a plan that shows auto-renew
	// off and gives the buyer no way to stop it. A renewal carries the
	// mandate it was paid by, and that one stays.
	if ent != nil && ent.subscriptionID != nil && *ent.subscriptionID != "" && *ent.subscriptionID != o.subscription() {
		if err := s.d.Jobs.InsertTx(ctx, tx, CancelSubscriptionArgs{SubscriptionID: *ent.subscriptionID}, nil); err != nil {
			return err
		}
	}
	var renewal *int64
	if o.AutoRenew {
		r := o.Breakdown.BasePaise
		renewal = &r
	}
	var (
		status   string
		starts   *time.Time
		ends     *time.Time
		planDays = days
		pending  = 0
	)
	wasEnded := ent == nil || ent.Status == "ended"
	switch {
	case ent != nil && ent.Status == "active":
		e := ist.Extend(*ent.EndsAt, days)
		status, starts, ends = "active", ent.StartsAt, &e
	case ent != nil && ent.Status == "waiting":
		// Days wait with the plan until the first listing goes live.
		status, planDays, pending = "waiting", ent.PlanDays, ent.pendingDays+days
	default:
		live := o.audience == "tenant"
		if o.audience == "publisher" && s.Hooks.HasLive != nil {
			if live, err = s.Hooks.HasLive(ctx, tx, o.userID); err != nil {
				return err
			}
		}
		if live {
			e := ist.PlanEnd(now, days)
			status, starts, ends = "active", &now, &e
		} else {
			status = "waiting"
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO billing.entitlements (user_id, audience, status, plan_days, pending_days, auto_renew, starts_at, ends_at,
			renewal_price_paise, renewal_plan_code, source_order_id, subscription_id, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (user_id, audience) DO UPDATE SET status = excluded.status, plan_days = excluded.plan_days,
			pending_days = excluded.pending_days, auto_renew = excluded.auto_renew, starts_at = excluded.starts_at,
			ends_at = excluded.ends_at, renewal_price_paise = excluded.renewal_price_paise,
			renewal_plan_code = excluded.renewal_plan_code, source_order_id = excluded.source_order_id,
			subscription_id = CASE WHEN excluded.auto_renew THEN excluded.subscription_id END,
			updated_at = excluded.updated_at`,
		o.userID, o.audience, status, planDays, pending, o.AutoRenew, starts, ends, renewal, o.Plan.Code, o.ID,
		nonEmpty(o.subscription()), now)
	if err != nil {
		return err
	}
	// Renewing in time restores listings paused for the expired plan (BR-15).
	if o.audience == "publisher" && wasEnded && s.Hooks.Restored != nil {
		return s.Hooks.Restored(ctx, tx, o.userID)
	}
	return nil
}

// grantBoost features one live listing for the days bought (section 4.7).
func (s *Service) grantBoost(ctx context.Context, tx pgx.Tx, o *Order, days int) error {
	if o.listingID == nil {
		return errors.New("boost order without listing")
	}
	now := s.d.Now()
	start := now
	var current *time.Time
	if err := tx.QueryRow(ctx, `SELECT max(ends_at) FROM billing.boosts WHERE listing_id = $1 AND status = 'active'`, *o.listingID).Scan(&current); err != nil {
		return err
	}
	if current != nil && current.After(now) {
		start = *current
	}
	_, err := tx.Exec(ctx, `INSERT INTO billing.boosts (id, listing_id, publisher_id, order_id, days, starts_at, ends_at, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'active')`, ids.New(), *o.listingID, o.userID, o.ID, days, start, ist.PlanEnd(start, days))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE search.listing_search SET featured_until = $2 WHERE listing_id = $1`, *o.listingID, ist.PlanEnd(start, days))
	return err
}

// Entitlement returns the user's plan for an audience.
func (s *Service) Entitlement(ctx context.Context, p auth.Principal, audience string) (*Entitlement, error) {
	if audience != "tenant" && audience != "publisher" {
		return nil, apperr.Field("audience", "Choose tenant or publisher.")
	}
	return s.Ent.Get(ctx, s.d.Pool, p.UserID, audience)
}

// playPaidUntil is the plan end for the day Google reports a subscription
// paid up to: 11:59:59 pm IST on that day.
func playPaidUntil(expiry time.Time) time.Time {
	return ist.Date(expiry).AddDate(0, 0, 1).Add(-time.Second).UTC()
}

// cancelPlayRenewal stops the renewals of a plan bought as a Google Play
// subscription. Google takes the payments, so auto-renew is off only once
// Google has been told: switched off here alone, the buyer would be charged
// again and the next renewal would switch it back on. A plan that was not
// bought on Google Play has nothing to cancel there.
func (s *Service) cancelPlayRenewal(ctx context.Context, orderID string) error {
	if !ids.Valid(orderID) {
		return nil
	}
	var ref *string
	err := s.d.Pool.QueryRow(ctx, `SELECT provider_order_id FROM billing.orders
		WHERE id = $1 AND gateway = 'googlePlay' AND auto_renew`, orderID).Scan(&ref)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	token, ok := strings.CutPrefix(deref(ref), "play:")
	if !ok || token == "" {
		return nil
	}
	err = s.d.Play.CancelSubscription(ctx, token)
	var pe *payments.ProviderError
	if errors.As(err, &pe) {
		switch pe.Status {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusGone:
			// Google has no renewal left to stop: the subscription was
			// cancelled in Google Play already, or it has expired.
			return nil
		}
	}
	if err != nil {
		return providerError(err)
	}
	return nil
}

// SetAutoRenew turns auto-renew off (the current period continues) or on
// again where the provider allows it.
func (s *Service) SetAutoRenew(ctx context.Context, p auth.Principal, audience string, enabled bool) (*Entitlement, error) {
	ent, err := s.Entitlement(ctx, p, audience)
	if err != nil {
		return nil, err
	}
	if ent == nil {
		return nil, apperr.New(apperr.NotFound)
	}
	if enabled && !ent.AutoRenew {
		return nil, apperr.Msg(apperr.Conflict, "Buy a plan with auto-renew to turn it on again.")
	}
	if !enabled && ent.AutoRenew {
		if ent.subscriptionID != nil {
			gw, err := s.subscriptionGateway(ctx, *ent.subscriptionID)
			if err != nil {
				return nil, err
			}
			if err := gw.CancelSubscription(ctx, *ent.subscriptionID); err != nil {
				return nil, providerError(err)
			}
		} else if err := s.cancelPlayRenewal(ctx, ent.sourceOrderID); err != nil {
			return nil, err
		}
		err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE billing.entitlements SET auto_renew = false, renewal_price_paise = NULL, updated_at = $3
				WHERE user_id = $1 AND audience = $2`, p.UserID, audience, s.d.Now())
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return s.Ent.Get(ctx, s.d.Pool, p.UserID, audience)
}

// subscriptionGateway is the gateway a subscription was created with: it is
// always cancelled there, whichever gateway takes new payments now.
func (s *Service) subscriptionGateway(ctx context.Context, subscriptionID string) (payments.Gateway, error) {
	var name *string
	err := s.d.Pool.QueryRow(ctx, `SELECT gateway FROM billing.orders WHERE provider_subscription_id = $1`, subscriptionID).Scan(&name)
	if err != nil {
		return nil, err
	}
	gw, ok := s.d.Gateways.Get(deref(name))
	if !ok {
		return nil, errors.New("billing: subscription " + subscriptionID + " has no known gateway")
	}
	return gw, nil
}

// closeAccount ends a closed account's plans without refund and cancels
// auto-renew (section 3.5).
func (s *Service) closeAccount(ctx context.Context, tx pgx.Tx, userID, _ string) error {
	rows, err := tx.Query(ctx, `SELECT e.subscription_id, coalesce(o.gateway, '') FROM billing.entitlements e
		LEFT JOIN billing.orders o ON o.provider_subscription_id = e.subscription_id
		WHERE e.user_id = $1 AND e.subscription_id IS NOT NULL AND e.auto_renew`, userID)
	if err != nil {
		return err
	}
	var subs []CancelSubscriptionArgs
	for rows.Next() {
		var a CancelSubscriptionArgs
		if err := rows.Scan(&a.SubscriptionID, &a.Gateway); err != nil {
			rows.Close()
			return err
		}
		subs = append(subs, a)
	}
	rows.Close()
	// A mandate left uncancelled keeps debiting a closed account: a failed
	// read stops the closure rather than skipping the cancellation.
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range subs {
		if err := s.d.Jobs.InsertTx(ctx, tx, a, nil); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE billing.entitlements SET status = 'ended', auto_renew = false, ends_at = least(coalesce(ends_at, $2), $2), updated_at = $2
		WHERE user_id = $1`, userID, s.d.Now())
	return err
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
