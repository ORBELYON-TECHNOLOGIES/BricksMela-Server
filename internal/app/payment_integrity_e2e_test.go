package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/billing"
)

// cashfreePaid is Cashfree's "payment succeeded" webhook for an order.
func cashfreePaid(orderID, payID string, rupees float64) map[string]any {
	return map[string]any{"type": "PAYMENT_SUCCESS_WEBHOOK", "data": map[string]any{
		"order":   map[string]any{"order_id": orderID},
		"payment": map[string]any{"cf_payment_id": json.Number(payID), "payment_status": "SUCCESS", "payment_amount": rupees, "payment_currency": "INR"}}}
}

func confirmOrder(t *testing.T, c *apptest.Client, id string) string {
	t.Helper()
	r := c.Do(http.MethodPost, "/orders/"+id+"/confirm", map[string]any{}, apptest.Key()).Must(t, http.StatusOK)
	return r.Body["state"].(string)
}

// TestDuplicatePaymentRefundedByFinance covers a second payment that the
// automatic refund could not return (section 4.6): it waits for Finance, and
// approving it refunds that payment only. The order stays paid, its plan
// stays active and no credit note is issued: the buyer paid twice and keeps
// what the first payment bought.
func TestDuplicatePaymentRefundedByFinance(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	o := order(t, tenant, "tenant30", false, []string{"cashfree"}).Must(t, http.StatusOK)
	id := o.Body["id"].(string)
	e.Cashfree.Pay(id)
	if s := confirmOrder(t, tenant, id); s != "success" {
		t.Fatalf("paid order: %s", s)
	}

	// The buyer is charged a second time; Cashfree refuses the automatic refund.
	second := e.Cashfree.Pay(id)
	e.Cashfree.RefundsRefused = true
	if code := cashfreeWebhook(t, e, cashfreePaid(id, second, 118), e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("second payment webhook: %d", code)
	}
	e.RunJobs("billing.duplicateRefund")
	e.Cashfree.RefundsRefused = false
	if e.Cashfree.Refunds() != 0 {
		t.Fatalf("refunds while Cashfree refused: %d", e.Cashfree.Refunds())
	}
	queue := super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK).Body["items"].([]any)
	if len(queue) != 1 {
		t.Fatalf("Finance queue: %v", queue)
	}
	item := queue[0].(map[string]any)
	refundID := item["id"].(string)
	var reason, forPayment string
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT reason, provider_payment_id FROM billing.refunds WHERE id = $1`, refundID).
		Scan(&reason, &forPayment); err != nil {
		t.Fatal(err)
	}
	if item["status"] != "due" || item["amountPaise"].(float64) != 11800 || forPayment != second || !strings.Contains(reason, second) {
		t.Fatalf("duplicate refund in the queue: %v (reason %q, payment %q)", item, reason, forPayment)
	}

	super.c.Do(http.MethodPost, "/refunds/"+refundID+"/approve", map[string]any{"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	if e.Cashfree.Refunds() != 1 {
		t.Fatalf("refunds after approval: %d", e.Cashfree.Refunds())
	}
	var payStatus, firstStatus, refundStatus, entStatus string
	var creditNotes, ledger int
	var ledgerPaise int64
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT
		(SELECT status FROM billing.payments WHERE order_id = $1 AND provider_payment_id = $2),
		(SELECT status FROM billing.payments WHERE order_id = $1 AND provider_payment_id <> $2),
		(SELECT status FROM billing.refunds WHERE id = $3),
		(SELECT status FROM billing.entitlements WHERE source_order_id = $1),
		(SELECT count(*) FROM billing.invoices WHERE order_id = $1 AND is_credit_note),
		(SELECT count(*) FROM billing.ledger WHERE order_id = $1 AND kind = 'duplicateRefund'),
		(SELECT coalesce(sum(amount_paise), 0) FROM billing.ledger WHERE order_id = $1 AND kind = 'duplicateRefund')`,
		id, second, refundID).Scan(&payStatus, &firstStatus, &refundStatus, &entStatus, &creditNotes, &ledger, &ledgerPaise); err != nil {
		t.Fatal(err)
	}
	if payStatus != "refundPending" || firstStatus != "success" || refundStatus != "paid" {
		t.Fatalf("second payment %s, first payment %s, refund %s", payStatus, firstStatus, refundStatus)
	}
	if state := orderState(t, e, id); state != "success" || entStatus != "active" || creditNotes != 0 {
		t.Fatalf("approving a duplicate refund touched the purchase: order %s, plan %s, %d credit notes", state, entStatus, creditNotes)
	}
	if ledger != 1 || ledgerPaise != -11800 {
		t.Fatalf("ledger: %d duplicate refund lines, %d paise", ledger, ledgerPaise)
	}
	// Approving twice refunds once.
	if r := super.c.Do(http.MethodPost, "/refunds/"+refundID+"/approve", map[string]any{"totp": super.totp(e)}, ""); r.Status != http.StatusConflict {
		t.Fatalf("second approval: %s", r.Raw)
	}
	// The automatic refund job run again (a late retry) changes nothing.
	e.Periodic(billing.DuplicateRefundArgs{OrderID: id, PaymentID: second, Provider: "cashfree", AmountPaise: 11800})
	_ = e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM billing.ledger WHERE order_id = $1 AND kind = 'duplicateRefund'`, id).Scan(&ledger)
	if e.Cashfree.Refunds() != 1 || ledger != 1 {
		t.Fatalf("a retried refund job: %d refunds, %d ledger lines", e.Cashfree.Refunds(), ledger)
	}
}

// TestRefundCancelsMandateAndNumbersInSeries covers a refunded auto-renew
// plan (its mandate is cancelled, so the buyer is not charged again) and the
// numbering of invoices and credit notes: each is its own series with no gaps
// (section 4.5).
func TestRefundCancelsMandateAndNumbersInSeries(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	numbers := func(creditNote bool) []string {
		t.Helper()
		rows, err := e.App.D.Pool.Query(ctx, `SELECT number FROM billing.invoices WHERE is_credit_note = $1 ORDER BY issued_at, number`, creditNote)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, n[strings.LastIndex(n, "/")+1:])
		}
		return out
	}

	tara := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tara, "9830011111")
	o := order(t, tara, "tenant30", true, []string{"cashfree"}).Must(t, http.StatusOK)
	id := o.Body["id"].(string)
	sub := checkout(t, o)["subscriptionRef"].(string)
	e.Cashfree.Authorize(sub)
	if s := confirmOrder(t, tara, id); s != "success" {
		t.Fatalf("mandate order: %s", s)
	}
	omar := signUp(t, e, "tenant", "omar@example.com", "Omar Khan")
	verifyWhatsApp(t, e, omar, "9830022222")
	o2 := order(t, omar, "tenant7", false, []string{"cashfree"}).Must(t, http.StatusOK)
	e.Cashfree.Pay(o2.Body["id"].(string))
	if s := confirmOrder(t, omar, o2.Body["id"].(string)); s != "success" {
		t.Fatalf("second order: %s", s)
	}

	// Finance refunds the first purchase.
	if _, err := e.App.D.Pool.Exec(ctx, `INSERT INTO billing.refunds (id, order_id, user_id, amount_paise, reason, status, requested_at, updated_at)
		SELECT gen_random_uuid(), id, user_id, total_paise, 'requested by the buyer', 'due', $2, $2 FROM billing.orders WHERE id = $1`,
		id, e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	queue := super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK).Body["items"].([]any)
	if len(queue) != 1 {
		t.Fatalf("Finance queue: %v", queue)
	}
	super.c.Do(http.MethodPost, "/refunds/"+queue[0].(map[string]any)["id"].(string)+"/approve", map[string]any{"totp": super.totp(e)}, "").
		Must(t, http.StatusNoContent)
	e.RunJobs()
	if state := orderState(t, e, id); state != "refunded" {
		t.Fatalf("refunded order: %s", state)
	}
	if len(e.Cashfree.Cancelled) != 1 || e.Cashfree.Cancelled[0] != sub {
		t.Fatalf("the mandate of a refunded plan was not cancelled: %v", e.Cashfree.Cancelled)
	}

	// A third purchase: invoices run 1, 2, 3 and the credit note is number 1.
	nina := signUp(t, e, "tenant", "nina@example.com", "Nina Roy")
	verifyWhatsApp(t, e, nina, "9830033333")
	o3 := order(t, nina, "tenant7", false, []string{"cashfree"}).Must(t, http.StatusOK)
	e.Cashfree.Pay(o3.Body["id"].(string))
	if s := confirmOrder(t, nina, o3.Body["id"].(string)); s != "success" {
		t.Fatalf("third order: %s", s)
	}
	if inv, cn := strings.Join(numbers(false), " "), strings.Join(numbers(true), " "); inv != "000001 000002 000003" || cn != "000001" {
		t.Fatalf("invoice numbers %q, credit note numbers %q", inv, cn)
	}
}

// TestReplacedMandateIsCancelled covers a buyer with an auto-renew plan who
// buys again with a new mandate: the earlier mandate is cancelled, or both
// would charge the buyer at every renewal.
func TestReplacedMandateIsCancelled(t *testing.T) {
	e := apptest.New(t)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	var subs []string
	for range 2 {
		o := order(t, tenant, "tenant30", true, []string{"cashfree"}).Must(t, http.StatusOK)
		sub := checkout(t, o)["subscriptionRef"].(string)
		e.Cashfree.Authorize(sub)
		if s := confirmOrder(t, tenant, o.Body["id"].(string)); s != "success" {
			t.Fatalf("mandate order: %s", s)
		}
		subs = append(subs, sub)
		e.RunJobs()
	}
	if len(e.Cashfree.Cancelled) != 1 || e.Cashfree.Cancelled[0] != subs[0] {
		t.Fatalf("mandates %v, cancelled %v: want only the first cancelled", subs, e.Cashfree.Cancelled)
	}
}

// TestOneTimePurchaseEndsTheMandate covers a buyer with an auto-renew plan
// who then buys a one-time plan: the plan no longer renews, so its mandate is
// cancelled at the gateway. Left active, it would keep debiting a plan that
// shows auto-renew off and offers the buyer no way to stop it.
func TestOneTimePurchaseEndsTheMandate(t *testing.T) {
	e := apptest.New(t)
	tenant := signUp(t, e, "tenant", "meera@example.com", "Meera Nair")
	verifyWhatsApp(t, e, tenant, "9830022222")
	mandate := order(t, tenant, "tenant30", true, []string{"cashfree"}).Must(t, http.StatusOK)
	sub := checkout(t, mandate)["subscriptionRef"].(string)
	e.Cashfree.Authorize(sub)
	if s := confirmOrder(t, tenant, mandate.Body["id"].(string)); s != "success" {
		t.Fatalf("mandate order: %s", s)
	}
	e.RunJobs()
	if len(e.Cashfree.Cancelled) != 0 {
		t.Fatalf("cancelled before any second purchase: %v", e.Cashfree.Cancelled)
	}

	buy(t, e, tenant, "tenant7")
	e.RunJobs()
	if len(e.Cashfree.Cancelled) != 1 || e.Cashfree.Cancelled[0] != sub {
		t.Fatalf("cancelled %v: want the mandate %s", e.Cashfree.Cancelled, sub)
	}
	ent := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
	if ent["autoRenew"] != false || ent["status"] != "active" {
		t.Fatalf("after the one-time purchase: %v", ent)
	}
}

// TestReconciliationReachesEveryOrder covers a payment whose confirmation and
// webhook were both lost while many older checkouts lie abandoned (section
// 4.6): reconciliation still reaches it, and does not ask the gateway about
// the same abandoned checkout on every run.
func TestReconciliationReachesEveryOrder(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	idle := signUp(t, e, "tenant", "idle@example.com", "Idle Buyer")
	verifyWhatsApp(t, e, idle, "9830011111")
	abandoned := order(t, idle, "tenant7", false, []string{"cashfree"}).Must(t, http.StatusOK).Body["id"].(string)
	// 1,200 older abandoned checkouts: copies of that order.
	const older = 1200
	if _, err := e.App.D.Pool.Exec(ctx, `INSERT INTO billing.orders
		SELECT (jsonb_populate_record(o, jsonb_build_object('id', gen_random_uuid(), 'provider_order_id', 'abandoned-' || g,
			'idempotency_key', 'abandoned-' || g, 'created_at', $2::timestamptz - g * interval '1 second'))).*
		FROM billing.orders o, generate_series(1, $3::int) g WHERE o.id = $1`, abandoned, e.Clock.Now().Add(-3*time.Hour), older); err != nil {
		t.Fatal(err)
	}
	buyer := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, buyer, "9830022222")
	paid := order(t, buyer, "tenant7", false, []string{"cashfree"}).Must(t, http.StatusOK).Body["id"].(string)
	e.Cashfree.Pay(paid) // paid at Cashfree; the app never confirmed and no webhook came
	e.Advance(10 * time.Minute)

	checks := func() int { return e.Cashfree.PaymentChecks }
	e.Periodic(billing.ReconcileArgs{})
	if got := checks(); got != 1000 {
		t.Fatalf("first run asked Cashfree about %d orders, want a bounded 1000", got)
	}
	e.Periodic(billing.ReconcileArgs{})
	if state := orderState(t, e, paid); state != "success" {
		t.Fatalf("the paid order behind %d abandoned checkouts is %s after two runs", older, state)
	}
	if got := checks(); got != older+2 {
		t.Fatalf("after two runs Cashfree was asked about %d orders, want each of %d once", got, older+2)
	}
	// Nothing is due again yet.
	e.Periodic(billing.ReconcileArgs{})
	if got := checks(); got != older+2 {
		t.Fatalf("a third run at once asked again: %d checks", got)
	}
	// A recent unpaid order is asked about again after five minutes; the
	// old ones only once an hour.
	e.Advance(6 * time.Minute)
	e.Periodic(billing.ReconcileArgs{})
	if got := checks(); got != older+3 {
		t.Fatalf("six minutes later %d checks, want one more (the recent unpaid order)", got)
	}
	e.Advance(61 * time.Minute)
	e.Periodic(billing.ReconcileArgs{})
	if got := checks(); got != older+3+1000 {
		t.Fatalf("an hour later %d checks, want another bounded 1000", got)
	}

	// Cashfree not answering: the run stops asking after the first failure
	// and leaves the orders due for the next run.
	e.Advance(61 * time.Minute)
	e.Cashfree.Down = true
	e.Periodic(billing.ReconcileArgs{})
	e.Cashfree.Down = false
	before := checks()
	e.Periodic(billing.ReconcileArgs{})
	if got := checks() - before; got != 1000 {
		t.Fatalf("after an outage the next run checked %d orders, want 1000", got)
	}
}

// TestWebhookIsRecordedOnlyWhenProcessed covers SEC-09 without losing
// payments: an event whose processing failed (here: the order is locked and
// the request runs out of time) is not marked as seen, so the gateway's retry
// is processed. A Redis outage does not refuse a signed payment event.
func TestWebhookIsRecordedOnlyWhenProcessed(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	id := order(t, tenant, "tenant30", false, []string{"cashfree"}).Must(t, http.StatusOK).Body["id"].(string)
	later := order(t, tenant, "tenant7", false, []string{"cashfree"}).Must(t, http.StatusOK).Body["id"].(string)
	raw, _ := json.Marshal(cashfreePaid(id, e.Cashfree.Pay(id), 118))
	headers := apptest.CashfreeWebhook(raw, e.Clock.Now())

	// Another transaction holds the order while the event arrives.
	tx, err := e.App.D.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM billing.orders WHERE id = $1 FOR UPDATE`, id); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	err = e.App.Billing.GatewayWebhook(short, "cashfree", headers, raw)
	cancel()
	_ = tx.Rollback(ctx)
	if err == nil {
		t.Fatal("an event that could not be processed was reported as handled")
	}
	if state := orderState(t, e, id); state != "pending" {
		t.Fatalf("order after the failed event: %s", state)
	}
	// Cashfree sends the same event again.
	deliver := func(body []byte, h http.Header) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, e.Server.URL+"/v1/webhooks/cashfree", bytes.NewReader(body))
		req.Header = h
		res, err := e.Server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if code := deliver(raw, headers); code != http.StatusNoContent || orderState(t, e, id) != "success" {
		t.Fatalf("retried event: %d, order %s - the payment was lost", code, orderState(t, e, id))
	}
	// And a third time: handled once.
	var payments int
	if code := deliver(raw, headers); code != http.StatusNoContent {
		t.Fatalf("replayed event: %d", code)
	}
	_ = e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM billing.payments WHERE order_id = $1`, id).Scan(&payments)
	if payments != 1 {
		t.Fatalf("%d payments recorded for one event", payments)
	}

	// Redis is down: a signed payment event is still processed.
	laterEvent, _ := json.Marshal(cashfreePaid(later, e.Cashfree.Pay(later), 59))
	e.StopRedis()
	if code := deliver(laterEvent, apptest.CashfreeWebhook(laterEvent, e.Clock.Now())); code != http.StatusNoContent || orderState(t, e, later) != "success" {
		t.Fatalf("payment event during a Redis outage: %d, order %s", code, orderState(t, e, later))
	}
}

// TestPromoLimitHolds covers BR-26's total limit under load: a code that may
// be used once is used once, however many buyers apply it at the same moment
// and whichever way they pay.
func TestPromoLimitHolds(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	super.c.Do(http.MethodPost, "/promo", map[string]any{"code": "FIRSTFREE", "kind": "freeTrial", "value": 7, "totalLimit": 1,
		"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	super.c.Do(http.MethodPost, "/promo", map[string]any{"code": "HALFONCE", "kind": "percentOff", "value": 50, "totalLimit": 1,
		"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	used := func(code string) int {
		t.Helper()
		var n int
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT used FROM billing.promo_codes WHERE code = $1`, code).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Free trial: eight buyers at once, one trial.
	const buyers = 8
	clients := make([]*apptest.Client, buyers)
	for i := range clients {
		clients[i] = signUp(t, e, "tenant", "trial"+string(rune('a'+i))+"@example.com", "Trial Buyer")
	}
	states := make([]string, buyers)
	var wg sync.WaitGroup
	for i, c := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := c.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant30", "channel": "online", "gateways": []string{"cashfree"},
				"promoCode": "FIRSTFREE"}, apptest.Key())
			if r.Status == http.StatusOK {
				states[i], _ = r.Body["state"].(string)
			} else {
				states[i] = r.Code()
			}
		}()
	}
	wg.Wait()
	granted := 0
	for _, s := range states {
		switch s {
		case "success":
			granted++
		case "PROMO_INVALID":
		default:
			t.Fatalf("free trial order answered %q (all: %v)", s, states)
		}
	}
	var plans int
	_ = e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM billing.entitlements WHERE status = 'active'`).Scan(&plans)
	if granted != 1 || used("FIRSTFREE") != 1 || plans != 1 {
		t.Fatalf("a once-only free trial gave %d plans (%d entitlements, used %d): %v", granted, plans, used("FIRSTFREE"), states)
	}

	// Discount: two buyers open a checkout while the code is still free, and
	// both pay. The first payment uses the code; the second is held for
	// staff (the buyer paid a discounted price the code no longer gives).
	var orders []string
	for i, email := range []string{"tara@example.com", "omar@example.com"} {
		c := signUp(t, e, "tenant", email, "Paying Buyer")
		verifyWhatsApp(t, e, c, "983004444"+string(rune('1'+i)))
		o := c.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant30", "channel": "online", "gateways": []string{"cashfree"},
			"promoCode": "HALFONCE", "billingPincode": "700091"}, apptest.Key()).Must(t, http.StatusOK)
		orders = append(orders, o.Body["id"].(string))
		clients[i] = c
	}
	for i, id := range orders {
		e.Cashfree.Pay(id)
		want := []string{"success", "reconciliationRequired"}[i]
		if s := confirmOrder(t, clients[i], id); s != want {
			t.Fatalf("payment %d with a once-only code: order %s, want %s", i+1, s, want)
		}
	}
	if used("HALFONCE") != 1 {
		t.Fatalf("once-only discount used %d times", used("HALFONCE"))
	}
}
