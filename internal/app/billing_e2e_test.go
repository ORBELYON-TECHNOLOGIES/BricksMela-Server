package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"bricksmela/backend/internal/app"
	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/billing"
	"bricksmela/backend/internal/listing"
)

func webhook(t *testing.T, e *apptest.Env, body map[string]any, eventID, signature string) int {
	t.Helper()
	raw, _ := json.Marshal(body)
	if signature == "" {
		signature = apptest.WebhookSignature(raw)
	}
	req, _ := http.NewRequest(http.MethodPost, e.Server.URL+"/v1/webhooks/razorpay", bytes.NewReader(raw))
	req.Header.Set("X-Razorpay-Signature", signature)
	req.Header.Set("X-Razorpay-Event-Id", eventID)
	res, err := e.Server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestPaymentsWebhooksDuplicatesAndStacking(t *testing.T) {
	e := apptest.New(t)
	e.UseGateway("razorpay") // the Razorpay adapter, kept for the move to the company
	tenant := signUp(t, e, "tenant", "payal@example.com", "Payal Jain")

	// An order the app never confirmed is completed by the webhook.
	o := tenant.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant30", "channel": "razorpay", "autoRenew": false}, apptest.Key()).
		Must(t, http.StatusOK)
	if o.Body["breakdown"].(map[string]any)["gstPaise"].(float64) != 1800 {
		t.Fatalf("GST on 100 must be 18: %s", o.Raw)
	}
	rzpOrder := o.Body["razorpayOrderId"].(string)
	payID, _ := e.Pay.Pay(rzpOrder, 11800)
	ev := map[string]any{"event": "payment.captured", "created_at": e.Clock.Now().Unix(), "payload": map[string]any{
		"payment": map[string]any{"entity": map[string]any{"id": payID, "order_id": rzpOrder, "amount": 11800, "currency": "INR", "status": "captured"}}}}
	if s := webhook(t, e, ev, "evt_1", "bad-signature"); s != http.StatusUnauthorized {
		t.Fatalf("unsigned webhook accepted: %d", s)
	}
	if s := webhook(t, e, ev, "evt_1", ""); s != http.StatusNoContent {
		t.Fatalf("webhook: %d", s)
	}
	if s := webhook(t, e, ev, "evt_1", ""); s != http.StatusNoContent {
		t.Fatalf("replayed webhook: %d", s)
	}
	sub := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
	if sub["status"] != "active" {
		t.Fatalf("plan not active after webhook: %v", sub)
	}
	firstEnd, _ := time.Parse(time.RFC3339, sub["endsAt"].(string))
	// 30-day plan started 2 Nov 10 am IST ends 2 Dec 11:59:59 pm IST.
	if want := time.Date(2026, 12, 2, 18, 29, 59, 0, time.UTC); !firstEnd.Equal(want) {
		t.Fatalf("plan end %v, want %v", firstEnd, want)
	}

	// A second, different verified payment for the same order is a genuine
	// double charge: kept for review and refunded automatically.
	secondPayment, _ := e.Pay.Pay(rzpOrder, 11800)
	secondEvent := map[string]any{"event": "payment.captured", "created_at": e.Clock.Now().Unix(), "payload": map[string]any{
		"payment": map[string]any{"entity": map[string]any{"id": secondPayment, "order_id": rzpOrder, "amount": 11800, "currency": "INR", "status": "captured"}}}}
	webhook(t, e, secondEvent, "evt_2", "")
	e.RunJobs("billing.duplicateRefund")
	if len(e.Pay.Refunds) != 1 {
		t.Fatalf("duplicate payment not refunded: %v", e.Pay.Refunds)
	}
	var plans int
	_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM billing.entitlements`).Scan(&plans)
	afterDuplicate := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
	if afterDuplicate["endsAt"] != sub["endsAt"] {
		t.Fatal("a double charge extended the plan")
	}

	// Buying while active adds the days after the current end (section 4.1).
	buy(t, e, tenant, "tenant7")
	stacked := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
	stackedEnd, _ := time.Parse(time.RFC3339, stacked["endsAt"].(string))
	if want := firstEnd.AddDate(0, 0, 7); !stackedEnd.Equal(want) {
		t.Fatalf("stacked end %v, want %v", stackedEnd, want)
	}

	// After the last day, access ends within a minute.
	e.Advance(stackedEnd.Sub(e.Clock.Now()) + time.Second)
	e.Periodic(billing.ExpireArgs{})
	// 37 idle days: the device session (30 days from last use) has ended.
	tenant.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusUnauthorized)
	tenant = signIn(t, e, "payal@example.com")
	expired := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
	if expired["status"] != "ended" {
		t.Fatalf("expired plan: %v", expired)
	}
}

func TestPromoFreeTrialAndValidation(t *testing.T) {
	e := apptest.New(t)
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	super.c.Do(http.MethodPost, "/promo", map[string]any{"code": "welcome50", "kind": "percentOff", "value": 50, "perUserLimit": 1,
		"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	super.c.Do(http.MethodPost, "/promo", map[string]any{"code": "TRIAL7", "kind": "freeTrial", "value": 7, "totp": super.totp(e)}, "").
		Must(t, http.StatusNoContent)
	tenant := signUp(t, e, "tenant", "dev@example.com", "Dev Mehta")

	q := tenant.Do(http.MethodPost, "/promo/validate", map[string]any{"planCode": "tenant30", "promoCode": "Welcome50"}, "").Must(t, http.StatusOK)
	// 50% of 100 = 50 off; GST 18% of 50 = 9.
	if q.Body["discountPaise"].(float64) != 5000 || q.Body["gstPaise"].(float64) != 900 {
		t.Fatalf("quote: %s", q.Raw)
	}
	if r := tenant.Do(http.MethodPost, "/promo/validate", map[string]any{"planCode": "tenant30", "promoCode": "NOPE99"}, ""); r.Code() != "PROMO_INVALID" {
		t.Fatalf("unknown promo: %s", r.Raw)
	}
	if r := tenant.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant30", "channel": "googlePlay", "promoCode": "WELCOME50"}, apptest.Key()); r.Code() != "PROMO_INVALID" {
		t.Fatalf("promo on Google Play: %s", r.Raw)
	}
	// A free trial needs no payment and makes no tax invoice.
	o := tenant.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant30", "channel": "razorpay", "promoCode": "trial7"}, apptest.Key()).
		Must(t, http.StatusOK)
	if o.Body["state"] != "success" {
		t.Fatalf("free trial: %s", o.Raw)
	}
	sub := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
	if sub["status"] != "active" || sub["planDays"].(float64) != 7 {
		t.Fatalf("trial plan: %v", sub)
	}
	if n := len(tenant.Do(http.MethodGet, "/me/invoices", nil, "").Must(t, http.StatusOK).Body["items"].([]any)); n != 0 {
		t.Fatalf("free trial made %d invoices", n)
	}
	// Owners cannot buy tenant plans (BR-05).
	owner := signUp(t, e, "owner", "own@example.com", "Om Prakash")
	if r := owner.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant7", "channel": "razorpay"}, apptest.Key()); r.Status != http.StatusForbidden {
		t.Fatalf("owner bought a tenant plan: %s", r.Raw)
	}
}

func TestPublisherOneTimePlanExpiryDeletesListings(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	sub := owner.Do(http.MethodGet, "/me/subscriptions?audience=publisher", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
	end, _ := time.Parse(time.RFC3339, sub["endsAt"].(string))
	e.Advance(end.Sub(e.Clock.Now()) + time.Minute)
	e.Periodic(billing.ExpireArgs{})
	// One-time plan: its listings are removed (BR-16).
	owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	guest := e.Client("/v1")
	r := guest.Do(http.MethodGet, "/listings/search?placeId=loc:01936b2f-0000-7000-8000-00000000a001", nil, "").Must(t, http.StatusOK)
	if r.Body["total"].(float64) != 0 {
		t.Fatalf("expired listing still in search: %s", r.Raw)
	}
	if e.Store.Has("public", "covers/"+id) {
		t.Fatal("public cover left behind")
	}
}

func TestReportsSuspendAndAccountDeletion(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	// 3 reports from different users within 7 days suspend it (section 6.6).
	for i, mail := range []string{"r1@example.com", "r2@example.com", "r3@example.com"} {
		u := signUp(t, e, "tenant", mail, "Reporter Number")
		u.Do(http.MethodPost, "/reports", map[string]any{"target": "listing", "targetId": id, "reason": "fake"}, "").Must(t, http.StatusNoContent)
		// The same user reporting twice counts once.
		u.Do(http.MethodPost, "/reports", map[string]any{"target": "listing", "targetId": id, "reason": "fake"}, "").Must(t, http.StatusNoContent)
		status := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK).Body["status"]
		if (i < 2 && status != "live") || (i == 2 && status != "suspended") {
			t.Fatalf("after %d reports: %v", i+1, status)
		}
	}
	// Account deletion with an email code; the listing goes with it.
	owner.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "confirm"}, apptest.Key()).Must(t, http.StatusNoContent)
	owner.Do(http.MethodDelete, "/me", map[string]string{"code": e.Mail.Code("owner@example.com")}, "").Must(t, http.StatusNoContent)
	owner.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusUnauthorized)
	var status string
	_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT status FROM listing.listings WHERE id = $1`, id).Scan(&status)
	if status != "deleted" {
		t.Fatalf("listing after account deletion: %s", status)
	}
	// After 30 days personal data is anonymised; legal records stay.
	e.Advance(31 * 24 * time.Hour)
	e.Periodic(app.PurgeArgs{})
	var email string
	_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT email FROM identity.users WHERE id = $1`, userIDByListing(t, e, id)).Scan(&email)
	if email == "owner@example.com" {
		t.Fatal("deleted account not anonymised")
	}
	var signatures int
	_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM declaration.signatures WHERE listing_id = $1`, id).Scan(&signatures)
	if signatures != 1 {
		t.Fatal("signed declaration was not kept")
	}
	// The email is free to sign up again.
	e.Client("/v1").Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signUp", "role": "owner", "email": "owner@example.com",
		"fullName": "Sunil Ghosh", "ageConfirmed": true, "termsAccepted": true}, apptest.Key()).Must(t, http.StatusNoContent)
}

func userIDByListing(t *testing.T, e *apptest.Env, listingID string) string {
	var id string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT publisher_id::text FROM listing.listings WHERE id = $1`, listingID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAvailabilityCheck(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	status := func() string {
		return owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK).Body["status"].(string)
	}
	// Reminder 7 days after confirmation; 3 days later 'not confirmed';
	// 14 days after the reminder, paused (BR-27).
	e.Advance(7*24*time.Hour + time.Hour)
	e.Periodic(listing.AvailabilityArgs{})
	if status() != "live" {
		t.Fatal("paused too early")
	}
	e.Advance(3*24*time.Hour + time.Hour)
	e.Periodic(listing.AvailabilityArgs{})
	if s := status(); s != "liveNotConfirmed" {
		t.Fatalf("after 3 days: %s", s)
	}
	owner.Do(http.MethodPost, "/me/listings/"+id+"/confirm-available", nil, "").Must(t, http.StatusOK)
	if s := status(); s != "live" {
		t.Fatalf("after confirming: %s", s)
	}
}

// signIn signs an existing account in with an email code.
func signIn(t *testing.T, e *apptest.Env, email string) *apptest.Client {
	t.Helper()
	c := e.Client("/v1")
	c.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signIn", "email": email}, apptest.Key()).Must(t, http.StatusNoContent)
	res := c.Do(http.MethodPost, "/auth/email/verify", map[string]any{"email": email, "code": e.Mail.Code(email)}, "").Must(t, http.StatusOK)
	c.Access, c.Refresh = res.Body["accessToken"].(string), res.Body["refreshToken"].(string)
	return c
}
