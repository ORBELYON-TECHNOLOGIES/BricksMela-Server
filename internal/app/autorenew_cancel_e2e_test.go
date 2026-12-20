package app_test

import (
	"context"
	"net/http"
	"testing"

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
