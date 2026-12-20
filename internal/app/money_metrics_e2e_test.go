package app_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/billing"
)

// The money counters on /metrics (OBS-01): orders created, paid and failed,
// the ledger's amounts, refunds, webhook outcomes and what reconciliation
// finds. Each is checked against real payments through the Cashfree
// stand-in, and nothing about the buyer, an order or a payment appears in
// the output.
func TestMoneyMetrics(t *testing.T) {
	e := apptest.New(t)
	c := e.App.Billing.Counts
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	want := func(what string, got, n int64) {
		t.Helper()
		if got != n {
			t.Fatalf("%s: %d, want %d", what, got, n)
		}
	}
	paid := func(id, payID string) map[string]any {
		return map[string]any{"type": "PAYMENT_SUCCESS_WEBHOOK", "data": map[string]any{
			"order":   map[string]any{"order_id": id},
			"payment": map[string]any{"cf_payment_id": json.Number(payID), "payment_status": "SUCCESS", "payment_amount": 118, "payment_currency": "INR"}}}
	}

	// One order, paid, reported by a webhook that is also forged, sent late
	// and sent twice.
	id := order(t, tenant, "tenant30", false, []string{"cashfree"}).Must(t, http.StatusOK).Body["id"].(string)
	want("orders created", c.Orders.Value("created"), 1)
	first := e.Cashfree.Pay(id)
	cashfreeWebhook(t, e, paid(id, first), e.Clock.Now(), true)
	want("forged webhooks", c.Webhooks.Value("cashfree", "badSignature"), 1)
	cashfreeWebhook(t, e, paid(id, first), e.Clock.Now().Add(-25*time.Hour), false)
	want("stale webhooks", c.Webhooks.Value("cashfree", "stale"), 1)
	want("orders paid before a valid webhook", c.Orders.Value("paid"), 0)
	cashfreeWebhook(t, e, paid(id, first), e.Clock.Now(), false)
	want("processed webhooks", c.Webhooks.Value("cashfree", "processed"), 1)
	want("orders paid", c.Orders.Value("paid"), 1)
	want("paise paid", c.Ledger.Value("payment"), 11800)
	cashfreeWebhook(t, e, paid(id, first), e.Clock.Now(), false)
	want("repeated webhooks", c.Webhooks.Value("cashfree", "duplicate"), 1)
	want("orders paid after the repeat", c.Orders.Value("paid"), 1)
	want("paise paid after the repeat", c.Ledger.Value("payment"), 11800)

	// A webhook for a gateway that does not exist is not counted: its name
	// is the caller's text and must never become a label.
	req, _ := http.NewRequest(http.MethodPost, e.Server.URL+"/v1/webhooks/stripe", strings.NewReader("{}"))
	if res, err := e.Server.Client().Do(req); err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown gateway webhook: %v %v", res, err)
	}

	// A second payment for the same order: counted, and refunded by the job.
	second := e.Cashfree.Pay(id)
	cashfreeWebhook(t, e, paid(id, second), e.Clock.Now(), false)
	want("duplicate payments", c.Orders.Value("duplicatePayment"), 1)
	e.RunJobs("billing.duplicateRefund")
	want("refunds paid", c.Refunds.Value("paid"), 1)
	want("paise refunded for the duplicate", c.Ledger.Value("duplicateRefund"), 11800)
	want("paise paid after the duplicate", c.Ledger.Value("payment"), 11800)

	// Two more orders that no webhook reports: one paid, one failed.
	// Reconciliation finds both.
	found := order(t, tenant, "tenant7", false, []string{"cashfree"}).Must(t, http.StatusOK).Body["id"].(string)
	failed := order(t, tenant, "tenant7", false, []string{"cashfree"}).Must(t, http.StatusOK).Body["id"].(string)
	want("orders created", c.Orders.Value("created"), 3)
	e.Cashfree.Pay(found)
	e.Cashfree.Fail(failed)
	e.Advance(3 * time.Minute)
	e.Periodic(billing.ReconcileArgs{})
	want("orders reconciliation asked about", c.Reconciled.Value("checked"), 2)
	want("payments reconciliation found", c.Reconciled.Value("paidFound"), 1)
	want("orders paid", c.Orders.Value("paid"), 2)
	want("orders failed", c.Orders.Value("failed"), 1)
	if orderState(t, e, found) != "success" || orderState(t, e, failed) != "failed" {
		t.Fatalf("after reconciliation: %s and %s", orderState(t, e, found), orderState(t, e, failed))
	}
	// Cashfree not answering: counted, and nothing is marked as checked.
	e.Advance(61 * time.Minute)
	e.Cashfree.Down = true
	e.Periodic(billing.ReconcileArgs{})
	e.Cashfree.Down = false
	want("reconciliation runs stopped by an outage", c.Reconciled.Value("gatewayDown"), 1)
	want("orders asked about during the outage", c.Reconciled.Value("checked"), 2)

	// What /metrics shows: the five families, with labels from fixed lists
	// only, and nothing that identifies the buyer, an order or a payment.
	var out bytes.Buffer
	e.App.Metrics.Write(&out)
	text := out.String()
	for _, line := range []string{
		`bm_orders_total{event="created"} 3`,
		`bm_orders_total{event="paid"} 2`,
		`bm_orders_total{event="failed"} 1`,
		`bm_orders_total{event="duplicatePayment"} 1`,
		`bm_ledger_paise_total{kind="payment"} `,
		`bm_ledger_paise_total{kind="duplicateRefund"} 11800`,
		`bm_refunds_total{event="paid"} 1`,
		`bm_payment_webhooks_total{gateway="cashfree",outcome="processed"} 2`,
		`bm_payment_webhooks_total{gateway="cashfree",outcome="badSignature"} 1`,
		`bm_payment_webhooks_total{gateway="cashfree",outcome="duplicate"} 1`,
		`bm_payment_webhooks_total{gateway="cashfree",outcome="stale"} 1`,
		`bm_reconciliation_orders_total{outcome="paidFound"} 1`,
		`bm_reconciliation_orders_total{outcome="gatewayDown"} 1`,
		"# TYPE bm_orders_total counter",
	} {
		if !strings.Contains(text, line) {
			t.Errorf("/metrics has no line %q", line)
		}
	}
	allowed := regexp.MustCompile(`^bm_(orders_total\{event="(created|paid|failed|reconciliationRequired|refunded|duplicatePayment)"\}` +
		`|ledger_paise_total\{kind="(payment|refund|duplicateRefund)"\}` +
		`|refunds_total\{event="(queued|paid|approved|failed)"\}` +
		`|payment_webhooks_total\{gateway="(cashfree|razorpay|googlePlay)",outcome="(processed|duplicate|ignored|stale|badSignature|badRequest|rateLimited|failed)"\}` +
		`|reconciliation_orders_total\{outcome="(checked|paidFound|reviewNeeded|gatewayDown)"\}) [0-9]+$`)
	money := 0
	for _, line := range strings.Split(text, "\n") {
		if regexp.MustCompile(`^bm_(orders|ledger|refunds|payment_webhooks|reconciliation)_`).MatchString(line) {
			money++
			if !allowed.MatchString(line) {
				t.Errorf("a money metric with a label outside the fixed lists: %s", line)
			}
		}
	}
	if money < 12 {
		t.Fatalf("only %d money metric lines:\n%s", money, text)
	}
	// Label values are where text could leak: none holds any of these, on
	// any line of the output (a bare number elsewhere is a count).
	var labels strings.Builder
	for _, m := range regexp.MustCompile(`\{[^}]*\}`).FindAllString(text, -1) {
		labels.WriteString(m)
	}
	for what, private := range map[string]string{"the buyer's email": "tara@example.com", "an order ID": id, "another order ID": found,
		"a payment ID": first, "the duplicate payment ID": second, "an unknown gateway name": "stripe", "the buyer's number": "9830011111"} {
		if strings.Contains(labels.String(), private) {
			t.Errorf("a label on /metrics contains %s", what)
		}
	}
	if strings.Contains(text, "tara@example.com") || strings.Contains(text, id) || strings.Contains(text, found) {
		t.Error("/metrics contains the buyer's email or an order ID")
	}
}
