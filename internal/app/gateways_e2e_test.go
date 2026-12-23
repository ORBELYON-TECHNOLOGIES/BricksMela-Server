package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/billing"
	"bricksmela/backend/internal/platform/settings"
)

// order opens a checkout as an app build that can open the given payment
// screens (nil: an app build that sends the old "razorpay" channel).
func order(t *testing.T, c *apptest.Client, plan string, autoRenew bool, gateways []string) *apptest.Response {
	t.Helper()
	body := map[string]any{"planCode": plan, "channel": "online", "gateways": gateways, "autoRenew": autoRenew, "billingPincode": "700091"}
	if gateways == nil {
		body = map[string]any{"planCode": plan, "channel": "razorpay", "autoRenew": autoRenew, "billingPincode": "700091"}
	}
	return c.Do(http.MethodPost, "/orders", body, apptest.Key())
}

func checkout(t *testing.T, o *apptest.Response) map[string]any {
	t.Helper()
	c, ok := o.Body["checkout"].(map[string]any)
	if !ok {
		t.Fatalf("no checkout: %s", o.Raw)
	}
	return c
}

func orderState(t *testing.T, e *apptest.Env, id string) string {
	t.Helper()
	var state string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT state FROM billing.orders WHERE id = $1`, id).Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

func cashfreeWebhook(t *testing.T, e *apptest.Env, body map[string]any, at time.Time, tamper bool) int {
	t.Helper()
	raw, _ := json.Marshal(body)
	h := apptest.CashfreeWebhook(raw, at)
	if tamper {
		raw = append(raw[:len(raw)-1], []byte(`,"x":1}`)...)
	}
	req, _ := http.NewRequest(http.MethodPost, e.Server.URL+"/v1/webhooks/cashfree", bytes.NewReader(raw))
	req.Header = h
	res, err := e.Server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// subEvent is a Cashfree subscription payment webhook.
func subEvent(kind, sub, payID, payType, status string, rupees float64) map[string]any {
	return map[string]any{"type": kind, "data": map[string]any{"payment_id": "pid-" + payID, "cf_payment_id": payID,
		"subscription_id": sub, "payment_type": payType, "payment_amount": rupees, "payment_currency": "INR", "payment_status": status}}
}

// TestCashfreeOnly covers the current stage: every new online payment goes
// to Cashfree, Razorpay never receives one, and app builds that cannot open
// Cashfree are asked to update rather than sent elsewhere.
func TestCashfreeOnly(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	current := []string{"cashfree", "razorpay"}

	// Cashfree needs the buyer's phone: verify a number first.
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	if r := order(t, tenant, "tenant7", false, current); r.Code() != "NUMBER_NOT_VERIFIED" {
		t.Fatalf("no verified number: %s", r.Raw)
	}
	verifyWhatsApp(t, e, tenant, "9830011111")

	// An app build that opens Razorpay only is never sent there.
	for _, gws := range [][]string{nil, {"razorpay"}} {
		if r := order(t, tenant, "tenant7", false, gws); r.Code() != "UNAVAILABLE" || !strings.Contains(string(r.Raw), "Update") {
			t.Fatalf("Razorpay-only app %v: %s", gws, r.Raw)
		}
	}

	o := order(t, tenant, "tenant7", false, current).Must(t, http.StatusOK)
	id := o.Body["id"].(string)
	co := checkout(t, o)
	if o.Body["gateway"] != "cashfree" || co["session"] != "session_"+id || co["orderRef"] != id || o.Body["razorpayOrderId"] != nil ||
		o.Body["channel"] != "online" {
		t.Fatalf("Cashfree checkout: %s", o.Raw)
	}
	cust := e.Cashfree.Orders[id]["customer_details"].(map[string]any)
	if cust["customer_phone"] != "9830011111" || cust["customer_email"] != "tara@example.com" {
		t.Fatalf("Cashfree customer: %v", cust)
	}
	// Nothing paid yet: confirming leaves it pending.
	if r := tenant.Do(http.MethodPost, "/orders/"+id+"/confirm", map[string]any{}, "c1-"+id).Must(t, http.StatusOK); r.Body["state"] != "pending" {
		t.Fatalf("unpaid: %s", r.Raw)
	}
	e.Cashfree.Pay(id)
	if r := tenant.Do(http.MethodPost, "/orders/"+id+"/confirm", map[string]any{}, "c2-"+id).Must(t, http.StatusOK); r.Body["state"] != "success" {
		t.Fatalf("paid at Cashfree: %s", r.Raw)
	}
	tenant.Do(http.MethodPost, "/orders/"+id+"/confirm", map[string]any{}, "c3-"+id).Must(t, http.StatusOK)
	var payments int
	_ = e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM billing.payments WHERE order_id = $1 AND provider = 'cashfree'`, id).Scan(&payments)
	if payments != 1 {
		t.Fatalf("payments recorded: %d", payments)
	}
	// The tax invoice is issued and emailed as a PDF.
	e.RunJobs()
	var mailed bool
	for _, m := range e.Mail.Sent {
		if m.To == "tara@example.com" && strings.Contains(m.Subject, "tax invoice") && len(m.Attachments) == 1 &&
			m.Attachments[0].MIME == "application/pdf" && bytes.HasPrefix(m.Attachments[0].Data, []byte("%PDF")) {
			mailed = true
		}
	}
	if !mailed {
		t.Fatal("invoice not emailed with its PDF")
	}
	if e.Pay.Orders() != 0 || len(e.Pay.Subscriptions) != 0 {
		t.Fatalf("Razorpay received new payments: %d orders, %v subscriptions", e.Pay.Orders(), e.Pay.Subscriptions)
	}
}

// TestNoFallback covers Cashfree not answering: the buyer is told to try
// again, nothing is stored, and no other gateway is tried.
func TestNoFallback(t *testing.T) {
	e := apptest.New(t)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	e.Cashfree.Down = true
	if r := order(t, tenant, "tenant30", false, []string{"cashfree", "razorpay"}); r.Status != http.StatusServiceUnavailable {
		t.Fatalf("Cashfree down: %s", r.Raw)
	}
	var orders int
	_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM billing.orders`).Scan(&orders)
	if orders != 0 || e.Pay.Orders() != 0 {
		t.Fatalf("orders stored %d, Razorpay orders %d", orders, e.Pay.Orders())
	}
	// Back up: the same buyer pays normally.
	e.Cashfree.Down = false
	e.Advance(61 * time.Second)
	if o := order(t, tenant, "tenant30", false, []string{"cashfree", "razorpay"}).Must(t, http.StatusOK); o.Body["gateway"] != "cashfree" {
		t.Fatalf("after the outage: %s", o.Raw)
	}
}

// TestCashfreeAutoRenew covers a Cashfree mandate end to end: the
// authorisation pays the first period, periodic debits renew, failures are
// reported, a refund of a renewal goes through the subscription, and
// turning auto-renew off cancels the mandate.
func TestCashfreeAutoRenew(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	user := userID(t, e, "tara@example.com")

	o := order(t, tenant, "tenant30", true, []string{"cashfree", "razorpay"}).Must(t, http.StatusOK)
	id := o.Body["id"].(string)
	co := checkout(t, o)
	sub, _ := co["subscriptionRef"].(string)
	if o.Body["gateway"] != "cashfree" || sub != id || co["session"] != "sub_session_"+id {
		t.Fatalf("mandate checkout: %s", o.Raw)
	}
	mandate := e.Cashfree.Subscriptions[sub]
	plan := mandate["plan_details"].(map[string]any)
	auth := mandate["authorization_details"].(map[string]any)
	firstRenewal, _ := time.Parse(time.RFC3339, mandate["subscription_first_charge_time"].(string))
	if plan["plan_amount"] != json.Number("118.00") || plan["plan_intervals"] != json.Number("30") ||
		auth["authorization_amount"] != json.Number("118.00") || !firstRenewal.Equal(e.Clock.Now().AddDate(0, 0, 30)) {
		t.Fatalf("mandate: %v", mandate)
	}

	// The buyer approves the mandate: its authorisation pays the first period.
	e.Cashfree.Authorize(sub)
	if r := tenant.Do(http.MethodPost, "/orders/"+id+"/confirm", map[string]any{}, "c-"+id).Must(t, http.StatusOK); r.Body["state"] != "success" {
		t.Fatalf("authorised: %s", r.Raw)
	}
	ends := func() time.Time {
		t.Helper()
		var at time.Time
		var renew bool
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT ends_at, auto_renew FROM billing.entitlements WHERE user_id = $1 AND subscription_id = $2`,
			user, sub).Scan(&at, &renew); err != nil || !renew {
			t.Fatalf("entitlement: %v %v", err, renew)
		}
		return at
	}
	first := ends()

	// A periodic debit renews the plan, once, however often it is reported.
	charge := e.Cashfree.Charge(sub, "SUCCESS")
	ev := subEvent("SUBSCRIPTION_PAYMENT_SUCCESS", sub, charge, "CHARGE", "SUCCESS", 118)
	for range 2 {
		if code := cashfreeWebhook(t, e, ev, e.Clock.Now(), false); code != http.StatusNoContent {
			t.Fatalf("renewal webhook: %d", code)
		}
	}
	if got := ends(); !got.Equal(first.AddDate(0, 0, 30)) {
		t.Fatalf("renewed end %v, want %v", got, first.AddDate(0, 0, 30))
	}
	var renewalID string
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT order_id::text FROM billing.payments WHERE provider = 'cashfree' AND provider_payment_id = $1`,
		charge).Scan(&renewalID); err != nil {
		t.Fatal(err)
	}
	// A failed debit tells the buyer.
	failed := e.Cashfree.Charge(sub, "FAILED")
	cashfreeWebhook(t, e, subEvent("SUBSCRIPTION_PAYMENT_FAILED", sub, failed, "CHARGE", "FAILED", 118), e.Clock.Now(), false)
	e.RunJobs()
	if e.Mail.Count("renewal payment failed") != 1 {
		t.Fatal("renewal failure not reported")
	}

	// A renewal payment is refunded through the subscription, once, even when
	// the refund job runs again.
	refund := billing.DuplicateRefundArgs{OrderID: renewalID, PaymentID: charge, Provider: "cashfree", AmountPaise: 11800}
	e.Periodic(refund)
	e.Periodic(refund)
	if e.Cashfree.Refunds() != 1 {
		t.Fatalf("subscription refunds: %d", e.Cashfree.Refunds())
	}

	// Turning auto-renew off cancels the mandate at Cashfree.
	tenant.Do(http.MethodPatch, "/me/subscriptions", map[string]any{"audience": "tenant", "autoRenew": false}, "").Must(t, http.StatusOK)
	if len(e.Cashfree.Cancelled) != 1 || e.Cashfree.Cancelled[0] != sub {
		t.Fatalf("cancelled: %v", e.Cashfree.Cancelled)
	}
	if len(e.Pay.Subscriptions) != 0 || len(e.Pay.Cancelled) != 0 {
		t.Fatal("Razorpay was used for a Cashfree subscription")
	}
}

// TestMoveToRazorpay covers the future move: once Razorpay is the active
// gateway, new payments go there only, while Cashfree keeps serving the
// orders, refunds and mandates it already holds.
func TestMoveToRazorpay(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	current := []string{"cashfree", "razorpay"}

	// Bought at Cashfree: a one-time order and a mandate.
	paid := order(t, tenant, "tenant30", false, current).Must(t, http.StatusOK)
	payOrder(t, e, tenant, paid)
	subOrder := order(t, tenant, "tenant7", true, current).Must(t, http.StatusOK)
	sub := checkout(t, subOrder)["subscriptionRef"].(string)
	e.Cashfree.Authorize(sub)
	tenant.Do(http.MethodPost, "/orders/"+subOrder.Body["id"].(string)+"/confirm", map[string]any{}, "c-sub").Must(t, http.StatusOK)

	e.UseGateway("razorpay")
	cashfreeOrders := len(e.Cashfree.Orders)

	// New payments go to Razorpay; Razorpay auto-renew needs its plan set up.
	// Another buyer makes the purchase: a one-time plan bought by the first
	// buyer would end their Cashfree mandate (the last purchase decides).
	other := signUp(t, e, "tenant", "mira@example.com", "Mira Das")
	verifyWhatsApp(t, e, other, "9830033333")
	o := order(t, other, "tenant7", false, current).Must(t, http.StatusOK)
	if o.Body["gateway"] != "razorpay" || checkout(t, o)["publicKey"] == nil || len(e.Cashfree.Orders) != cashfreeOrders {
		t.Fatalf("after the move: %s", o.Raw)
	}
	if r := order(t, tenant, "tenant7", true, current); r.Code() != "UNAVAILABLE" {
		t.Fatalf("auto-renew without a Razorpay plan: %s", r.Raw)
	}
	// A forged Razorpay proof is refused; the real one settles the order.
	oid := o.Body["id"].(string)
	payID, sig := e.Pay.Pay(checkout(t, o)["orderRef"].(string), orderTotal(t, e, oid))
	if r := other.Do(http.MethodPost, "/orders/"+oid+"/confirm", map[string]any{"paymentId": payID, "signature": "forged"}, "f-"+oid); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("forged proof: %s", r.Raw)
	}
	if r := other.Do(http.MethodPost, "/orders/"+oid+"/confirm", map[string]any{"paymentId": payID, "signature": sig}, "ok-"+oid).Must(t, http.StatusOK); r.Body["state"] != "success" {
		t.Fatalf("Razorpay payment: %s", r.Raw)
	}

	// The Cashfree mandate still renews through Cashfree and is cancelled
	// there; the Cashfree order is refunded there.
	charge := e.Cashfree.Charge(sub, "SUCCESS")
	price, _ := e.Cashfree.Subscriptions[sub]["plan_details"].(map[string]any)["plan_amount"].(json.Number).Float64()
	if code := cashfreeWebhook(t, e, subEvent("SUBSCRIPTION_PAYMENT_SUCCESS", sub, charge, "CHARGE", "SUCCESS", price), e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("old mandate renewal: %d", code)
	}
	var renewals int
	_ = e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM billing.payments WHERE provider = 'cashfree' AND provider_payment_id = $1`, charge).Scan(&renewals)
	if renewals != 1 {
		t.Fatal("a Cashfree renewal after the move was not recorded")
	}
	var cashfreePaymentID string
	_ = e.App.D.Pool.QueryRow(ctx, `SELECT provider_payment_id FROM billing.payments WHERE order_id = $1`, paid.Body["id"]).Scan(&cashfreePaymentID)
	e.Periodic(billing.DuplicateRefundArgs{OrderID: paid.Body["id"].(string), PaymentID: cashfreePaymentID, Provider: "cashfree", AmountPaise: 11800})
	if e.Cashfree.Refunds() != 1 || len(e.Pay.Refunds) != 0 {
		t.Fatalf("refund of a Cashfree payment: Cashfree %d, Razorpay %v", e.Cashfree.Refunds(), e.Pay.Refunds)
	}
	tenant.Do(http.MethodPatch, "/me/subscriptions", map[string]any{"audience": "tenant", "autoRenew": false}, "").Must(t, http.StatusOK)
	if len(e.Cashfree.Cancelled) != 1 || len(e.Pay.Cancelled) != 0 {
		t.Fatalf("old mandate cancelled at Cashfree %v, Razorpay %v", e.Cashfree.Cancelled, e.Pay.Cancelled)
	}
}

func orderTotal(t *testing.T, e *apptest.Env, id string) int64 {
	t.Helper()
	var total int64
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT total_paise FROM billing.orders WHERE id = $1`, id).Scan(&total); err != nil {
		t.Fatal(err)
	}
	return total
}

// TestCashfreeWebhooksAndRefunds covers signed Cashfree events (forged,
// replayed and stale ones ignored) and refunds that are safe to retry.
func TestCashfreeWebhooksAndRefunds(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	o := order(t, tenant, "tenant30", false, []string{"cashfree"}).Must(t, http.StatusOK)
	id := o.Body["id"].(string)
	paid := func(payID string) map[string]any {
		return map[string]any{"type": "PAYMENT_SUCCESS_WEBHOOK", "data": map[string]any{
			"order":   map[string]any{"order_id": id},
			"payment": map[string]any{"cf_payment_id": json.Number(payID), "payment_status": "SUCCESS", "payment_amount": 118, "payment_currency": "INR"}}}
	}
	first := e.Cashfree.Pay(id)
	if code := cashfreeWebhook(t, e, paid(first), e.Clock.Now(), true); code != http.StatusUnauthorized {
		t.Fatalf("forged webhook: %d", code)
	}
	if code := cashfreeWebhook(t, e, paid(first), e.Clock.Now().Add(-25*time.Hour), false); code != http.StatusNoContent || orderState(t, e, id) != "pending" {
		t.Fatalf("stale webhook acted on: %d", code)
	}
	if code := cashfreeWebhook(t, e, paid(first), e.Clock.Now(), false); code != http.StatusNoContent || orderState(t, e, id) != "success" {
		t.Fatalf("webhook: %d %s", code, orderState(t, e, id))
	}
	if code := cashfreeWebhook(t, e, paid(first), e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("replayed webhook: %d", code)
	}
	// An unknown gateway has no webhook.
	req, _ := http.NewRequest(http.MethodPost, e.Server.URL+"/v1/webhooks/stripe", strings.NewReader("{}"))
	if res, err := e.Server.Client().Do(req); err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown gateway webhook: %v %v", res, err)
	}

	// A second payment for the same order is refunded automatically, once,
	// even when the refund job runs again.
	second := e.Cashfree.Pay(id)
	cashfreeWebhook(t, e, paid(second), e.Clock.Now(), false)
	e.RunJobs("billing.duplicateRefund")
	if e.Cashfree.Refunds() != 1 {
		t.Fatalf("duplicate refunds: %d", e.Cashfree.Refunds())
	}
	e.Periodic(billing.DuplicateRefundArgs{OrderID: id, PaymentID: second, Provider: "cashfree", AmountPaise: 11800})
	if e.Cashfree.Refunds() != 1 {
		t.Fatalf("a retried refund refunded again: %d", e.Cashfree.Refunds())
	}
	refunded := map[string]any{"type": "REFUND_STATUS_WEBHOOK", "data": map[string]any{
		"refund": map[string]any{"cf_refund_id": 9001, "cf_payment_id": json.Number(second), "refund_status": "SUCCESS"}}}
	if code := cashfreeWebhook(t, e, refunded, e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("refund webhook: %d", code)
	}
	var status string
	_ = e.App.D.Pool.QueryRow(ctx, `SELECT status FROM billing.payments WHERE provider_payment_id = $1`, second).Scan(&status)
	if status != "refunded" {
		t.Fatalf("duplicate payment after refund: %s", status)
	}
}

// TestPaidAfterFailedAttempt covers a buyer whose first try failed and whose
// second try in the same payment screen succeeded: confirming, or the
// reconciliation job, still completes the order.
func TestPaidAfterFailedAttempt(t *testing.T) {
	e := apptest.New(t)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	failThenPay := func() string {
		o := order(t, tenant, "tenant30", false, []string{"cashfree"}).Must(t, http.StatusOK)
		id := o.Body["id"].(string)
		failed := e.Cashfree.Fail(id)
		ev := map[string]any{"type": "PAYMENT_FAILED_WEBHOOK", "data": map[string]any{"order": map[string]any{"order_id": id},
			"payment": map[string]any{"cf_payment_id": json.Number(failed), "payment_status": "FAILED", "payment_amount": 118, "payment_currency": "INR"}}}
		cashfreeWebhook(t, e, ev, e.Clock.Now(), false)
		if s := orderState(t, e, id); s != "failed" {
			t.Fatalf("after a failed attempt: %s", s)
		}
		e.Cashfree.Pay(id)
		return id
	}
	id := failThenPay()
	if r := tenant.Do(http.MethodPost, "/orders/"+id+"/confirm", map[string]any{}, "c-"+id).Must(t, http.StatusOK); r.Body["state"] != "success" {
		t.Fatalf("paid on the second try: %s", r.Raw)
	}
	// The app never confirmed: reconciliation finds the payment.
	secondOrder := failThenPay()
	e.Advance(3 * time.Minute)
	e.Periodic(billing.ReconcileArgs{})
	if s := orderState(t, e, secondOrder); s != "success" {
		t.Fatalf("reconciled: %s", s)
	}
}

// TestInvoiceOnWhatsApp covers sending invoices by WhatsApp: to the verified
// number, as a PDF, once, and only while switched on.
func TestInvoiceOnWhatsApp(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	e.Set(settings.FeatureWhatsAppNotices, true)
	e.Set(settings.InvoiceWhatsAppTemplate, "invoice_pdf")
	buy(t, e, tenant, "tenant30")
	e.RunJobs()
	var number string
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT number FROM billing.invoices`).Scan(&number); err != nil {
		t.Fatal(err)
	}
	sent := func() int {
		n := 0
		for _, m := range e.Texts.Sent {
			if m.Channel == "whatsapp" && m.Template == "invoice_pdf" {
				if m.To != "919830011111" || m.Vars["1"] != number || !strings.HasSuffix(m.Document, ".pdf") ||
					!bytes.HasPrefix(m.DocumentData, []byte("%PDF")) {
					t.Fatalf("invoice message: %+v", m)
				}
				n++
			}
		}
		return n
	}
	if sent() != 1 {
		t.Fatalf("invoice WhatsApp messages: %d", sent())
	}
	// A retried job does not send it again.
	e.Periodic(billing.InvoiceSendArgs{Number: number, Channel: "whatsapp"})
	e.Periodic(billing.InvoiceSendArgs{Number: number, Channel: "email"})
	if sent() != 1 || e.Mail.Count(number) != 1 {
		t.Fatalf("resent: whatsapp %d, email %d", sent(), e.Mail.Count(number))
	}
	// Switched off: the next invoice goes by email only.
	e.Set(settings.InvoiceWhatsAppTemplate, "")
	buy(t, e, tenant, "tenant7")
	e.RunJobs()
	if sent() != 1 || e.Mail.Count("tax invoice") != 2 {
		t.Fatalf("after switching off: whatsapp %d, invoice emails %d", sent(), e.Mail.Count("tax invoice"))
	}
}

// TestRenewalDebitFollowsARunningPlan covers a buyer who turns on auto-renew
// by buying a plan while days of an earlier purchase are left. The new days
// are added after the running plan, so the first renewal is debited on the
// last day of the whole period.
//
// Before, the debit was set one plan length after the purchase: this buyer
// was debited for the renewal 30 days before the plan ran out, every period.
func TestRenewalDebitFollowsARunningPlan(t *testing.T) {
	e := apptest.New(t)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	first := order(t, tenant, "tenant30", false, []string{"cashfree"}).Must(t, http.StatusOK).Body["id"].(string)
	e.Cashfree.Pay(first)
	if s := confirmOrder(t, tenant, first); s != "success" {
		t.Fatalf("first purchase: %s", s)
	}
	o := order(t, tenant, "tenant30", true, []string{"cashfree"}).Must(t, http.StatusOK)
	sub, _ := checkout(t, o)["subscriptionRef"].(string)
	debit, err := time.Parse(time.RFC3339, e.Cashfree.Subscriptions[sub]["subscription_first_charge_time"].(string))
	if err != nil || !debit.Equal(e.Clock.Now().AddDate(0, 0, 60)) {
		t.Fatalf("first renewal debit at %s (%v), want 60 days from now, on the last day of both periods", debit, err)
	}
}

// TestAutoRenewOrderNeedsTheGateway covers an auto-renew purchase while the
// payment gateway cannot open the mandate: the buyer is told to try again
// and gets no checkout.
func TestAutoRenewOrderNeedsTheGateway(t *testing.T) {
	e := apptest.New(t)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	e.Cashfree.Down = true
	if r := order(t, tenant, "tenant30", true, []string{"cashfree"}); r.Status < 500 {
		t.Fatalf("an auto-renew order during a gateway outage: %d %s", r.Status, r.Raw)
	}
	e.Cashfree.Down = false
	o := order(t, tenant, "tenant30", true, []string{"cashfree"}).Must(t, http.StatusOK)
	if sub, _ := checkout(t, o)["subscriptionRef"].(string); sub == "" {
		t.Fatalf("no mandate once the gateway is back: %s", o.Raw)
	}
}
