package app_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// TestRazorpayRenewals covers auto-renew through Razorpay subscriptions
// (BR-14, BR-15, PLAN-02, REL-01): each subscription.charged renewal is its
// own order at the agreed price, extends the plan by its days exactly once
// (however often Razorpay repeats the event), and a renewal whose amount
// does not match goes to reconciliation instead of extending the plan.
func TestRazorpayRenewals(t *testing.T) {
	e := apptest.New(t)
	e.UseGateway("razorpay") // the Razorpay adapter, kept for the move to the company
	seedPlace(t, e)
	ctx := context.Background()
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	o := buy(t, e, tenant, "tenant7")
	orderID := o["id"].(string)
	user := userID(t, e, "tina@example.com")
	// The purchase was a Razorpay subscription (auto-renew at the agreed price).
	if _, err := e.App.D.Pool.Exec(ctx, `UPDATE billing.orders SET provider_subscription_id = 'sub_R1', auto_renew = true WHERE id = $1`, orderID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.App.D.Pool.Exec(ctx, `UPDATE billing.entitlements SET subscription_id = 'sub_R1', auto_renew = true WHERE user_id = $1`, user); err != nil {
		t.Fatal(err)
	}
	state := func() (time.Time, int, int) {
		t.Helper()
		var ends time.Time
		var success, review int
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT (SELECT ends_at FROM billing.entitlements WHERE user_id = $1),
				(SELECT count(*) FROM billing.orders WHERE user_id = $1 AND state = 'success'),
				(SELECT count(*) FROM billing.orders WHERE user_id = $1 AND state = 'reconciliationRequired')`, user).Scan(&ends, &success, &review); err != nil {
			t.Fatal(err)
		}
		return ends, success, review
	}
	before, orders, _ := state()
	var total int64
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT total_paise FROM billing.orders WHERE id = $1`, orderID).Scan(&total); err != nil {
		t.Fatal(err)
	}
	send := func(eventID, payID string, amount int64) {
		t.Helper()
		body := map[string]any{"event": "subscription.charged", "created_at": e.Clock.Now().Unix(), "payload": map[string]any{
			"subscription": map[string]any{"entity": map[string]any{"id": "sub_R1"}},
			"payment":      map[string]any{"entity": map[string]any{"id": payID, "amount": amount, "currency": "INR", "status": "captured"}}}}
		if code := webhook(t, e, body, eventID, ""); code != http.StatusNoContent {
			t.Fatalf("subscription.charged: %d", code)
		}
		e.RunJobs()
	}
	charged := func(eventID string, amount int64) string {
		t.Helper()
		payID, _ := e.Pay.Pay("sub_order_"+eventID, amount)
		send(eventID, payID, amount)
		return payID
	}
	// The renewal: one new order, the plan extended by 7 days.
	renewalPayment := charged("evt_ren_1", total)
	after, n, _ := state()
	if n != orders+1 || after.Sub(before) != 7*24*time.Hour {
		t.Fatalf("after a renewal: %d paid orders (was %d), end moved by %s, want +1 and 7 days", n, orders, after.Sub(before))
	}
	// Razorpay repeats the event, with its ID and with a new one: once only.
	send("evt_ren_1", renewalPayment, total)
	send("evt_ren_1_again", renewalPayment, total)
	if end, m, _ := state(); m != n || !end.Equal(after) {
		t.Fatalf("a repeated renewal: %d paid orders (want %d), end %v (want %v)", m, n, end, after)
	}
	// A renewal of the wrong amount waits for Finance; the plan is not extended.
	charged("evt_ren_2", total-100)
	end, m, review := state()
	if review != 1 || m != n || !end.Equal(after) {
		t.Fatalf("wrong renewal amount: %d for review, %d paid, end %v (want 1, %d, %v)", review, m, end, n, after)
	}
}
