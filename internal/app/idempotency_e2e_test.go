package app_test

import (
	"context"
	"net/http"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// An Idempotency-Key belongs to one request (section 25.1). A retry of the
// same request gets the first answer and makes nothing new; the same key
// with different details is refused with CONFLICT and changes nothing.
func TestIdempotencyKeyIsBoundToTheRequest(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	listing := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9000000001")
	count := func(table string) int {
		t.Helper()
		var n int
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	refused := func(what string, r *apptest.Response) {
		t.Helper()
		if r.Status != http.StatusConflict || r.Code() != "CONFLICT" {
			t.Fatalf("%s: want 409 CONFLICT, got %s", what, r.Raw)
		}
	}

	// Orders: the plan, the billing PIN code and the GSTIN are all part of
	// the request.
	orders := count("billing.orders")
	key := apptest.Key()
	order := online(map[string]any{"planCode": "tenant30", "autoRenew": false, "billingPincode": "700091"})
	first := tenant.Do(http.MethodPost, "/orders", order, key).Must(t, http.StatusOK)
	again := tenant.Do(http.MethodPost, "/orders", order, key).Must(t, http.StatusOK)
	if first.Body["id"] != again.Body["id"] {
		t.Fatalf("a retried order must be the same order: %s then %s", first.Raw, again.Raw)
	}
	for what, change := range map[string]map[string]any{
		"another plan":     {"planCode": "tenant7"},
		"another PIN code": {"billingPincode": "700064"},
		"a GSTIN added":    {"gstin": "19AAACB1234C1Z5"},
		"auto-renew on":    {"autoRenew": true},
	} {
		changed := map[string]any{}
		for k, v := range order {
			changed[k] = v
		}
		for k, v := range change {
			changed[k] = v
		}
		refused("order with "+what, tenant.Do(http.MethodPost, "/orders", changed, key))
	}
	if n := count("billing.orders"); n != orders+1 {
		t.Fatalf("%d orders made, want 1", n-orders)
	}
	// An order made before fingerprints were kept has none: its key replays.
	if _, err := e.App.D.Pool.Exec(ctx, `UPDATE billing.orders SET request_hash = NULL WHERE id = $1`, first.Body["id"]); err != nil {
		t.Fatal(err)
	}
	if r := tenant.Do(http.MethodPost, "/orders", online(map[string]any{"planCode": "tenant7", "billingPincode": "700091"}), key).
		Must(t, http.StatusOK); r.Body["id"] != first.Body["id"] {
		t.Fatalf("an order without a fingerprint must replay: %s", r.Raw)
	}

	// Tags: the listing in the path and the form are the request.
	leads := count("engagement.leads")
	key = apptest.Key()
	tag := map[string]any{"shareCall": true, "shareWhatsApp": false, "message": "Can I visit on Sunday?", "consent": true}
	lead := tenant.Do(http.MethodPost, "/listings/"+listing+"/tag", tag, key).Must(t, http.StatusOK)
	if r := tenant.Do(http.MethodPost, "/listings/"+listing+"/tag", tag, key).Must(t, http.StatusOK); r.Body["id"] != lead.Body["id"] {
		t.Fatalf("a retried Tag must be the same lead: %s", r.Raw)
	}
	refused("Tag with another message", tenant.Do(http.MethodPost, "/listings/"+listing+"/tag", map[string]any{"shareCall": true,
		"shareWhatsApp": false, "message": "Is it still free?", "consent": true}, key))
	refused("Tag on another listing", tenant.Do(http.MethodPost, "/listings/01936b2f-0000-7000-8000-00000000ffff/tag", tag, key))
	if n := count("engagement.leads"); n != leads+1 {
		t.Fatalf("%d leads made, want 1", n-leads)
	}

	// Tickets: the category and the message.
	tickets := count("support.tickets")
	key = apptest.Key()
	ticket := tenant.Do(http.MethodPost, "/support/tickets", map[string]any{"category": "payment", "message": "I was charged twice."}, key).
		Must(t, http.StatusOK)
	if r := tenant.Do(http.MethodPost, "/support/tickets", map[string]any{"category": "payment", "message": "I was charged twice."}, key).
		Must(t, http.StatusOK); r.Body["id"] != ticket.Body["id"] {
		t.Fatalf("a retried ticket must be the same ticket: %s", r.Raw)
	}
	refused("ticket with another message", tenant.Do(http.MethodPost, "/support/tickets",
		map[string]any{"category": "payment", "message": "Please call me."}, key))
	refused("ticket in another category", tenant.Do(http.MethodPost, "/support/tickets",
		map[string]any{"category": "account", "message": "I was charged twice."}, key))
	if n := count("support.tickets"); n != tickets+1 {
		t.Fatalf("%d tickets made, want 1", n-tickets)
	}

	// Sign-in codes: a retry sends no second email; the same key for another
	// address is refused, not answered as if a code had been sent.
	guest := e.Client("/v1")
	key = apptest.Key()
	e.RunJobs()
	sent := e.Mail.Count("")
	guest.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signIn", "email": "tara@example.com"}, key).Must(t, http.StatusNoContent)
	guest.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signIn", "email": "tara@example.com"}, key).Must(t, http.StatusNoContent)
	refused("code for another address", guest.Do(http.MethodPost, "/auth/email/otp",
		map[string]any{"purpose": "signIn", "email": "owner@example.com"}, key))
	e.RunJobs()
	if n := e.Mail.Count("") - sent; n != 1 {
		t.Fatalf("%d code emails sent, want 1", n)
	}
}
