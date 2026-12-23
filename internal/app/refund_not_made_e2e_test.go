package app_test

import (
	"context"
	"net/http"
	"testing"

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
