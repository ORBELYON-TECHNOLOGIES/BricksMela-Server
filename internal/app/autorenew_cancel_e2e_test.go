package app_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// TestDeletionCancelsAutoRenew covers DATA-02 with BR-14: deleting an
// account cancels its auto-renew at the gateway that created it (Razorpay
// here), so no later charge is taken; a subscription the gateway already
// cancelled is not retried for ever.
func TestDeletionCancelsAutoRenew(t *testing.T) {
	e := apptest.New(t)
	e.UseGateway("razorpay") // Razorpay's "already cancelled" answer; Cashfree's cancel is in gateways_e2e_test.go
	seedPlace(t, e)
	ctx := context.Background()
	for _, c := range []struct {
		email, sub string
		gone       bool
	}{{"tina@example.com", "sub_live", false}, {"omar@example.com", "sub_gone", true}} {
		user := signUp(t, e, "tenant", c.email, "Tina Paul")
		buy(t, e, user, "tenant7")
		// As if bought with auto-renew: the subscription belongs to the order
		// (and so to the gateway) that created it.
		if _, err := e.App.D.Pool.Exec(ctx, `WITH o AS (UPDATE billing.orders SET provider_subscription_id = $2, auto_renew = true
				WHERE user_id = $1 RETURNING id)
			UPDATE billing.entitlements SET subscription_id = $2, auto_renew = true WHERE user_id = $1`, userID(t, e, c.email), c.sub); err != nil {
			t.Fatal(err)
		}
		e.Pay.Gone[c.sub] = c.gone
		user.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "confirm"}, apptest.Key()).Must(t, http.StatusNoContent)
		user.Do(http.MethodDelete, "/me", map[string]string{"code": e.Mail.Code(c.email)}, "").Must(t, http.StatusNoContent)
		// The job must finish (a 400 from Razorpay means already cancelled).
		e.RunJobs()
		if n := e.Jobs("billing.cancelSubscription"); n != 0 {
			t.Fatalf("%s: %d cancellation jobs left to retry", c.sub, n)
		}
		var autoRenew bool
		var status string
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT auto_renew, status FROM billing.entitlements WHERE user_id = $1`,
			userID(t, e, c.email)).Scan(&autoRenew, &status); err != nil {
			t.Fatal(err)
		}
		if autoRenew || status != "ended" {
			t.Fatalf("%s after deletion: auto-renew %v, status %s", c.sub, autoRenew, status)
		}
	}
	if len(e.Pay.Cancelled) != 1 || e.Pay.Cancelled[0] != "sub_live" {
		t.Fatalf("Razorpay cancellations: %v, want [sub_live]", e.Pay.Cancelled)
	}
}

// TestDebitFromAReplacedMandateIsHeld covers a buyer who replaces an
// auto-renew plan with another one: the first mandate is to be cancelled,
// and a debit it still makes before the gateway has cancelled it does not
// renew anything. The payment is held for its refund.
//
// Before, that debit was applied as a renewal: the buyer paid twice for one
// period, and the plan was handed back to the mandate that had been
// replaced.
func TestDebitFromAReplacedMandateIsHeld(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	user := userID(t, e, "tara@example.com")
	mandate := func() string {
		t.Helper()
		o := order(t, tenant, "tenant30", true, []string{"cashfree"}).Must(t, http.StatusOK)
		id := o.Body["id"].(string)
		sub := checkout(t, o)["subscriptionRef"].(string)
		e.Cashfree.Authorize(sub)
		if s := confirmOrder(t, tenant, id); s != "success" {
			t.Fatalf("mandate order: %s", s)
		}
		return sub
	}
	old := mandate()
	current := mandate()
	plan := func() (string, time.Time) {
		t.Helper()
		var sub string
		var ends time.Time
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT subscription_id, ends_at FROM billing.entitlements WHERE user_id = $1 AND audience = 'tenant'`,
			user).Scan(&sub, &ends); err != nil {
			t.Fatal(err)
		}
		return sub, ends
	}
	_, before := plan()

	// The cancellation of the first mandate is still queued when it debits.
	charge := e.Cashfree.Charge(old, "SUCCESS")
	if code := cashfreeWebhook(t, e, subEvent("SUBSCRIPTION_PAYMENT_SUCCESS", old, charge, "CHARGE", "SUCCESS", 118), e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("webhook: %d", code)
	}
	if sub, ends := plan(); sub != current || !ends.Equal(before) {
		t.Fatalf("the plan after the replaced mandate's debit: mandate %s (want %s), ends %v (was %v)", sub, current, ends, before)
	}
	var state string
	var due int
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT o.state, (SELECT count(*) FROM billing.refunds r WHERE r.order_id = o.id AND r.status = 'due')
		FROM billing.payments p JOIN billing.orders o ON o.id = p.order_id
		WHERE p.provider = 'cashfree' AND p.provider_payment_id = $1`, charge).Scan(&state, &due); err != nil || state != "reconciliationRequired" || due != 1 {
		t.Fatalf("the replaced mandate's debit: order %q, %d refunds due (%v)", state, due, err)
	}
	e.RunJobs("billing.cancelSubscription")
	cancelled := 0
	for _, sub := range e.Cashfree.Cancelled {
		if sub == old {
			cancelled++
		}
		if sub == current {
			t.Fatal("the plan's own mandate was cancelled")
		}
	}
	if cancelled == 0 {
		t.Fatal("the replaced mandate was not cancelled")
	}

	// The plan's own mandate still renews it.
	renewal := e.Cashfree.Charge(current, "SUCCESS")
	cashfreeWebhook(t, e, subEvent("SUBSCRIPTION_PAYMENT_SUCCESS", current, renewal, "CHARGE", "SUCCESS", 118), e.Clock.Now(), false)
	if _, ends := plan(); !ends.Equal(before.AddDate(0, 0, 30)) {
		t.Fatalf("renewed end %v, want %v", ends, before.AddDate(0, 0, 30))
	}
}
