package app_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/apperr"
)

// TestRefundTheGatewayDidNotMakeStaysDue covers a refund approval that the
// payment gateway does not carry out: nothing changes, the refund stays due
// in the Finance queue (where the staff app offers to approve it again), the
// attempt is on record in the audit log although everything else was rolled
// back, and the next approval pays it once.
//
// Before, the approval wrote the status "failed" inside the transaction that
// its own error then rolled back, so no record of the attempt was kept.
func TestRefundTheGatewayDidNotMakeStaysDue(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	pool := e.App.D.Pool
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	o := order(t, tenant, "tenant7", false, []string{"cashfree"}).Must(t, http.StatusOK)
	orderID := o.Body["id"].(string)
	e.Cashfree.Pay(orderID)
	if s := confirmOrder(t, tenant, orderID); s != "success" {
		t.Fatalf("paid order: %s", s)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO billing.refunds (id, order_id, user_id, amount_paise, reason, status, requested_at, updated_at)
		SELECT gen_random_uuid(), id, user_id, total_paise, 'requested by the buyer', 'due', $2, $2 FROM billing.orders WHERE id = $1`,
		orderID, e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	queue := super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK).Body["items"].([]any)
	if len(queue) != 1 {
		t.Fatalf("Finance queue: %v", queue)
	}
	refundID := queue[0].(map[string]any)["id"].(string)

	count := func(what, query string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return n
	}
	audited := func(action string) int {
		t.Helper()
		return count("audit "+action, `SELECT count(*) FROM admin.audit_log WHERE action = $1 AND target = $2 AND staff_id IS NOT NULL`,
			action, "refund:"+refundID)
	}
	// stillDue checks that an approval the gateway did not carry out left
	// everything as it was.
	stillDue := func(when string, attempts int) {
		t.Helper()
		var status string
		var providerRef *string
		if err := pool.QueryRow(ctx, `SELECT status, provider_refund_id FROM billing.refunds WHERE id = $1`, refundID).Scan(&status, &providerRef); err != nil {
			t.Fatal(err)
		}
		if status != "due" || providerRef != nil {
			t.Errorf("%s: refund is %q with gateway reference %v, want due and none", when, status, providerRef)
		}
		if state := orderState(t, e, orderID); state != "success" {
			t.Errorf("%s: order is %s, want success", when, state)
		}
		if n := count("ledger", `SELECT count(*) FROM billing.ledger WHERE order_id = $1 AND kind = 'refund'`, orderID); n != 0 {
			t.Errorf("%s: %d refund lines in the ledger, want none", when, n)
		}
		if n := count("credit notes", `SELECT count(*) FROM billing.invoices WHERE order_id = $1 AND is_credit_note`, orderID); n != 0 {
			t.Errorf("%s: %d credit notes, want none", when, n)
		}
		if n := count("plan", `SELECT count(*) FROM billing.entitlements WHERE source_order_id = $1 AND status = 'ended'`, orderID); n != 0 {
			t.Errorf("%s: the plan was ended", when)
		}
		items := super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK).Body["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["status"] != "due" {
			t.Errorf("%s: Finance queue %v, want the refund still due", when, items)
		}
		if pending := super.c.Do(http.MethodGet, "/dashboard", nil, "").Must(t, http.StatusOK).Body["refundsPending"]; pending != float64(1) {
			t.Errorf("%s: dashboard shows %v refunds pending, want 1", when, pending)
		}
		if n := audited("refund.approveFailed"); n != attempts {
			t.Errorf("%s: %d failed attempts in the audit log, want %d", when, n, attempts)
		}
		if n := audited("refund.approve"); n != 0 {
			t.Errorf("%s: %d approvals in the audit log, want none", when, n)
		}
		if n := e.App.Billing.Counts.Refunds.Value("failed"); n != int64(attempts) {
			t.Errorf("%s: bm_refunds_total{event=\"failed\"} is %v, want %d", when, n, attempts)
		}
	}
	approve := func() *apptest.Response {
		t.Helper()
		return super.c.Do(http.MethodPost, "/refunds/"+refundID+"/approve", map[string]any{"totp": super.totp(e)}, "")
	}

	// Cashfree refuses the refund.
	e.Cashfree.RefundsRefused = true
	if res := approve(); res.Status != http.StatusServiceUnavailable || res.Code() != string(apperr.Unavailable) {
		t.Fatalf("approval while Cashfree refuses: %d %s", res.Status, res.Raw)
	}
	e.Cashfree.RefundsRefused = false
	stillDue("after a refused refund", 1)

	// Cashfree does not answer at all.
	e.Cashfree.Down = true
	if res := approve(); res.Status != http.StatusServiceUnavailable {
		t.Fatalf("approval while Cashfree is down: %d %s", res.Status, res.Raw)
	}
	e.Cashfree.Down = false
	stillDue("after an outage", 2)
	if e.Cashfree.Refunds() != 0 {
		t.Fatalf("refunds made at Cashfree: %d, want none yet", e.Cashfree.Refunds())
	}

	// Finance approves again and the refund is made, once.
	approve().Must(t, http.StatusNoContent)
	var status string
	var providerRef *string
	if err := pool.QueryRow(ctx, `SELECT status, provider_refund_id FROM billing.refunds WHERE id = $1`, refundID).Scan(&status, &providerRef); err != nil {
		t.Fatal(err)
	}
	if status != "paid" || providerRef == nil || *providerRef == "" {
		t.Errorf("refund after the approval: %q with gateway reference %v", status, providerRef)
	}
	if e.Cashfree.Refunds() != 1 {
		t.Errorf("refunds made at Cashfree: %d, want 1", e.Cashfree.Refunds())
	}
	if state := orderState(t, e, orderID); state != "refunded" {
		t.Errorf("order after the approval: %s", state)
	}
	if n := count("ledger", `SELECT count(*) FROM billing.ledger WHERE order_id = $1 AND kind = 'refund'`, orderID); n != 1 {
		t.Errorf("refund lines in the ledger: %d, want 1", n)
	}
	if audited("refund.approve") != 1 || audited("refund.approveFailed") != 2 {
		t.Errorf("audit log: %d approvals, %d failed attempts; want 1 and 2", audited("refund.approve"), audited("refund.approveFailed"))
	}
	if pending := super.c.Do(http.MethodGet, "/dashboard", nil, "").Must(t, http.StatusOK).Body["refundsPending"]; pending != float64(0) {
		t.Errorf("dashboard shows %v refunds pending after the approval, want 0", pending)
	}
	// A third approval is refused: it was handled.
	if res := approve(); res.Status != http.StatusConflict {
		t.Errorf("approving a paid refund again: %d %s", res.Status, res.Raw)
	}
}

// refundEvent is Cashfree's webhook about one refund.
func refundEvent(gatewayRefund, payment, status string) map[string]any {
	return map[string]any{"type": "REFUND_STATUS_WEBHOOK", "data": map[string]any{"refund": map[string]any{
		"cf_refund_id": json.Number(gatewayRefund), "cf_payment_id": json.Number(payment), "refund_status": status}}}
}

// TestRefundTheGatewayAcceptedAndDidNotPay covers a refund that Cashfree
// accepts and later cancels. The approval had recorded it as paid and told
// the buyer the money was coming. The cancellation puts the refund back in
// the Finance queue as failed and takes the amount back in the ledger; the
// next approval makes a new refund at the gateway, and the order, its credit
// note and the ended plan are settled once, not twice.
//
// Before, only a successful refund was read from the gateway's events, so a
// cancelled refund stayed "paid" for good.
func TestRefundTheGatewayAcceptedAndDidNotPay(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	pool := e.App.D.Pool
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	o := order(t, tenant, "tenant7", false, []string{"cashfree"}).Must(t, http.StatusOK)
	orderID := o.Body["id"].(string)
	payment := e.Cashfree.Pay(orderID)
	if s := confirmOrder(t, tenant, orderID); s != "success" {
		t.Fatalf("paid order: %s", s)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO billing.refunds (id, order_id, user_id, amount_paise, reason, status, requested_at, updated_at)
		SELECT gen_random_uuid(), id, user_id, total_paise, 'requested by the buyer', 'due', $2, $2 FROM billing.orders WHERE id = $1`,
		orderID, e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	refundID := super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK).Body["items"].([]any)[0].(map[string]any)["id"].(string)
	approve := func() {
		t.Helper()
		super.c.Do(http.MethodPost, "/refunds/"+refundID+"/approve", map[string]any{"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	}
	// state reads the refund, the net of its ledger lines and what the
	// approval settled.
	type state struct {
		status, gatewayRefund, order string
		ledgerPaise                  int64
		creditNotes, plansEnded      int
	}
	read := func() state {
		t.Helper()
		var s state
		if err := pool.QueryRow(ctx, `SELECT r.status, coalesce(r.provider_refund_id, ''), o.state,
				(SELECT coalesce(sum(amount_paise), 0) FROM billing.ledger WHERE order_id = o.id AND kind = 'refund'),
				(SELECT count(*) FROM billing.invoices WHERE order_id = o.id AND is_credit_note),
				(SELECT count(*) FROM billing.entitlements WHERE source_order_id = o.id AND status = 'ended')
			FROM billing.refunds r JOIN billing.orders o ON o.id = r.order_id WHERE r.id = $1`, refundID).
			Scan(&s.status, &s.gatewayRefund, &s.order, &s.ledgerPaise, &s.creditNotes, &s.plansEnded); err != nil {
			t.Fatal(err)
		}
		return s
	}
	var total int64
	if err := pool.QueryRow(ctx, `SELECT total_paise FROM billing.orders WHERE id = $1`, orderID).Scan(&total); err != nil {
		t.Fatal(err)
	}

	approve()
	paid := read()
	if want := (state{"paid", paid.gatewayRefund, "refunded", -total, 1, 1}); paid != want || paid.gatewayRefund == "" || e.Cashfree.Refunds() != 1 {
		t.Fatalf("after the approval: %+v, %d refunds at Cashfree", paid, e.Cashfree.Refunds())
	}

	// The refund is still on its way: nothing changes.
	if code := cashfreeWebhook(t, e, refundEvent(paid.gatewayRefund, payment, "PENDING"), e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("pending refund event: %d", code)
	}
	if got := read(); got != paid {
		t.Fatalf("a pending refund event changed the refund: %+v", got)
	}

	// Cashfree cancels it. A status event of the same refund that came
	// earlier (the pending one) does not hide this one.
	if code := cashfreeWebhook(t, e, refundEvent(paid.gatewayRefund, payment, "CANCELLED"), e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("cancelled refund event: %d", code)
	}
	notPaid := read()
	if want := (state{"failed", paid.gatewayRefund, "refunded", 0, 1, 1}); notPaid != want {
		t.Fatalf("after Cashfree cancelled the refund: %+v, want %+v", notPaid, want)
	}
	if n := e.App.Billing.Counts.Refunds.Value("failed"); n != 1 {
		t.Errorf("bm_refunds_total{event=\"failed\"} is %v, want 1 (the alert on failed refunds reads it)", n)
	}
	items := super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK).Body["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["status"] != "failed" {
		t.Errorf("Finance queue: %v, want the refund as failed", items)
	}
	if pending := super.c.Do(http.MethodGet, "/dashboard", nil, "").Must(t, http.StatusOK).Body["refundsPending"]; pending != float64(1) {
		t.Errorf("dashboard shows %v refunds pending, want 1", pending)
	}
	// The same event delivered again takes nothing back twice.
	cashfreeWebhook(t, e, refundEvent(paid.gatewayRefund, payment, "CANCELLED"), e.Clock.Now().Add(time.Minute), false)
	if got := read(); got != notPaid {
		t.Fatalf("the cancellation delivered twice: %+v", got)
	}

	// Finance approves again: a new refund at the gateway, and nothing
	// about the order settled a second time.
	approve()
	again := read()
	if want := (state{"paid", again.gatewayRefund, "refunded", -total, 1, 1}); again != want || again.gatewayRefund == paid.gatewayRefund {
		t.Fatalf("after the second approval: %+v (first gateway refund %s)", again, paid.gatewayRefund)
	}
	if e.Cashfree.Refunds() != 2 {
		t.Fatalf("refunds at Cashfree: %d, want 2", e.Cashfree.Refunds())
	}
	// A late event about the cancelled refund does not touch the new one.
	cashfreeWebhook(t, e, refundEvent(paid.gatewayRefund, payment, "FAILED"), e.Clock.Now(), false)
	if got := read(); got != again {
		t.Fatalf("an event about the old refund changed the new one: %+v", got)
	}
}

// TestAutomaticDuplicateRefundTheGatewayDidNotPay covers the refund of a
// second payment for one order, made without staff, that Cashfree later
// cancels: the payment goes back to waiting for its refund, the refund
// appears in the Finance queue as failed, and approving it refunds that
// payment anew and leaves the purchase alone.
func TestAutomaticDuplicateRefundTheGatewayDidNotPay(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	pool := e.App.D.Pool
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	o := order(t, tenant, "tenant30", false, []string{"cashfree"}).Must(t, http.StatusOK)
	orderID := o.Body["id"].(string)
	paidEvent := func(payID string) map[string]any {
		return map[string]any{"type": "PAYMENT_SUCCESS_WEBHOOK", "data": map[string]any{
			"order":   map[string]any{"order_id": orderID},
			"payment": map[string]any{"cf_payment_id": json.Number(payID), "payment_status": "SUCCESS", "payment_amount": 118, "payment_currency": "INR"}}}
	}
	cashfreeWebhook(t, e, paidEvent(e.Cashfree.Pay(orderID)), e.Clock.Now(), false)
	second := e.Cashfree.Pay(orderID)
	cashfreeWebhook(t, e, paidEvent(second), e.Clock.Now(), false)
	e.RunJobs("billing.duplicateRefund")
	var gatewayRefund string
	if err := pool.QueryRow(ctx, `SELECT reference FROM billing.ledger WHERE order_id = $1 AND kind = 'duplicateRefund'`, orderID).
		Scan(&gatewayRefund); err != nil || e.Cashfree.Refunds() != 1 {
		t.Fatalf("automatic refund: %v, %d refunds at Cashfree", err, e.Cashfree.Refunds())
	}
	read := func() (payment string, ledgerPaise int64, refunds int, refundStatus string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT
			(SELECT status FROM billing.payments WHERE order_id = $1 AND provider_payment_id = $2),
			(SELECT coalesce(sum(amount_paise), 0) FROM billing.ledger WHERE order_id = $1 AND kind = 'duplicateRefund'),
			(SELECT count(*) FROM billing.refunds WHERE order_id = $1),
			coalesce((SELECT status FROM billing.refunds WHERE order_id = $1 AND provider_payment_id = $2), '')`,
			orderID, second).Scan(&payment, &ledgerPaise, &refunds, &refundStatus); err != nil {
			t.Fatal(err)
		}
		return
	}
	if pay, ledger, n, _ := read(); pay != "refundPending" || ledger != -11800 || n != 0 {
		t.Fatalf("after the automatic refund: payment %s, ledger %d, %d refunds in the queue", pay, ledger, n)
	}

	if code := cashfreeWebhook(t, e, refundEvent(gatewayRefund, second, "CANCELLED"), e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("cancelled refund event: %d", code)
	}
	if pay, ledger, n, status := read(); pay != "duplicateReview" || ledger != 0 || n != 1 || status != "failed" {
		t.Fatalf("after Cashfree cancelled the refund: payment %s, ledger %d, %d refunds in the queue, status %q", pay, ledger, n, status)
	}
	items := super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK).Body["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["status"] != "failed" || items[0].(map[string]any)["amountPaise"].(float64) != 11800 {
		t.Fatalf("Finance queue: %v", items)
	}
	super.c.Do(http.MethodPost, "/refunds/"+items[0].(map[string]any)["id"].(string)+"/approve", map[string]any{"totp": super.totp(e)}, "").
		Must(t, http.StatusNoContent)
	if pay, ledger, n, status := read(); pay != "refundPending" || ledger != -11800 || n != 1 || status != "paid" {
		t.Fatalf("after the approval: payment %s, ledger %d, %d refunds in the queue, status %q", pay, ledger, n, status)
	}
	if e.Cashfree.Refunds() != 2 {
		t.Fatalf("refunds at Cashfree: %d, want 2", e.Cashfree.Refunds())
	}
	var entStatus string
	_ = pool.QueryRow(ctx, `SELECT status FROM billing.entitlements WHERE source_order_id = $1`, orderID).Scan(&entStatus)
	if state := orderState(t, e, orderID); state != "success" || entStatus != "active" {
		t.Fatalf("the purchase was touched: order %s, plan %s", state, entStatus)
	}
}

// TestHeldPaymentIsRefundedFromTheFinanceQueue covers a verified payment
// that is not applied to its order (here: confirmed more than 24 hours after
// the checkout was opened). The buyer has paid and received nothing, so the
// payment is recorded, its refund waits in the Finance queue, and approving
// it pays the buyer back and closes the order.
//
// Before, such an order only changed state: no payment was recorded and
// there was nothing staff could approve to return the money.
func TestHeldPaymentIsRefundedFromTheFinanceQueue(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	pool := e.App.D.Pool
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	o := order(t, tenant, "tenant30", false, []string{"cashfree"}).Must(t, http.StatusOK)
	orderID := o.Body["id"].(string)
	e.Clock.Advance(25 * time.Hour)
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	payment := e.Cashfree.Pay(orderID)
	if code := cashfreeWebhook(t, e, cashfreePaid(orderID, payment, 118), e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("payment webhook: %d", code)
	}
	type state struct {
		order, payment         string
		payments, refunds      int
		ledgerPaise            int64
		holds, plans, invoices int
	}
	read := func() state {
		t.Helper()
		var s state
		if err := pool.QueryRow(ctx, `SELECT
			(SELECT state FROM billing.orders WHERE id = $1),
			coalesce((SELECT status FROM billing.payments WHERE order_id = $1 AND provider_payment_id = $2), ''),
			(SELECT count(*) FROM billing.payments WHERE order_id = $1),
			(SELECT count(*) FROM billing.refunds WHERE order_id = $1),
			(SELECT coalesce(sum(amount_paise), 0) FROM billing.ledger WHERE order_id = $1),
			(SELECT count(*) FROM billing.order_events WHERE order_id = $1 AND state = 'reconciliationRequired'),
			(SELECT count(*) FROM billing.entitlements WHERE source_order_id = $1),
			(SELECT count(*) FROM billing.invoices WHERE order_id = $1)`, orderID, payment).
			Scan(&s.order, &s.payment, &s.payments, &s.refunds, &s.ledgerPaise, &s.holds, &s.plans, &s.invoices); err != nil {
			t.Fatal(err)
		}
		return s
	}
	held := state{order: "reconciliationRequired", payment: "duplicateReview", payments: 1, refunds: 1, holds: 1}
	if got := read(); got != held {
		t.Fatalf("a payment confirmed after 24 hours: %+v, want %+v", got, held)
	}
	// The same payment reported again (the webhook, then the buyer's own
	// confirmation) changes nothing.
	cashfreeWebhook(t, e, cashfreePaid(orderID, payment, 118), e.Clock.Now().Add(time.Minute), false)
	if s := confirmOrder(t, tenant, orderID); s != "reconciliationRequired" {
		t.Fatalf("order after the buyer confirmed: %s", s)
	}
	if got := read(); got != held {
		t.Fatalf("the held payment reported again: %+v, want %+v", got, held)
	}

	items := super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK).Body["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["status"] != "due" || items[0].(map[string]any)["amountPaise"].(float64) != 11800 {
		t.Fatalf("Finance queue: %v", items)
	}
	super.c.Do(http.MethodPost, "/refunds/"+items[0].(map[string]any)["id"].(string)+"/approve", map[string]any{"totp": super.totp(e)}, "").
		Must(t, http.StatusNoContent)
	closed := state{order: "refunded", payment: "refundPending", payments: 1, refunds: 1, ledgerPaise: -11800, holds: 1}
	if got := read(); got != closed || e.Cashfree.Refunds() != 1 {
		t.Fatalf("after Finance approved the refund: %+v, want %+v (%d refunds at Cashfree)", got, closed, e.Cashfree.Refunds())
	}
	var gatewayRefund string
	if err := pool.QueryRow(ctx, `SELECT provider_refund_id FROM billing.refunds WHERE order_id = $1`, orderID).Scan(&gatewayRefund); err != nil {
		t.Fatal(err)
	}
	cashfreeWebhook(t, e, refundEvent(gatewayRefund, payment, "SUCCESS"), e.Clock.Now(), false)
	closed.payment = "refunded"
	if got := read(); got != closed {
		t.Fatalf("after the refund reached the buyer: %+v, want %+v", got, closed)
	}
}

// TestFirstPurchaseCodeIsUsedOnce covers a code for first purchases applied
// to two orders opened before either was paid. The first payment buys its
// plan at the discount; the second is held and goes back to the buyer.
//
// Before, the rule was checked only when an order was opened, so both
// orders were fulfilled at the first-purchase price.
func TestFirstPurchaseCodeIsUsedOnce(t *testing.T) {
	e := apptest.New(t)
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	super.c.Do(http.MethodPost, "/promo", map[string]any{"code": "WELCOME50", "kind": "percentOff", "value": 50, "firstPurchaseOnly": true,
		"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	open := func(plan string) string {
		return tenant.Do(http.MethodPost, "/orders", map[string]any{"planCode": plan, "channel": "online", "gateways": []string{"cashfree"},
			"promoCode": "WELCOME50", "billingPincode": "700091"}, apptest.Key()).Must(t, http.StatusOK).Body["id"].(string)
	}
	first, second := open("tenant7"), open("tenant30")
	e.Cashfree.Pay(first)
	if s := confirmOrder(t, tenant, first); s != "success" {
		t.Fatalf("the first purchase: %s", s)
	}
	e.Cashfree.Pay(second)
	if s := confirmOrder(t, tenant, second); s != "reconciliationRequired" {
		t.Fatalf("a second order at the first-purchase price: %s", s)
	}
	var due int
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM billing.refunds WHERE order_id = $1 AND status = 'due'`, second).Scan(&due); err != nil || due != 1 {
		t.Fatalf("refunds waiting for the held payment: %d (%v)", due, err)
	}
}
