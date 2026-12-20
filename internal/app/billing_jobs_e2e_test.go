package app_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/billing"
)

// TestBillingJobs covers PLAN-05 reminders (3 days and 1 day before the end),
// reconciliation of a payment whose confirmation never arrived (section 4.6),
// invoice PDFs, auto-renew changes and plan expiry.
func TestBillingJobs(t *testing.T) {
	ist := time.FixedZone("IST", 5*3600+1800)
	e := apptest.New(t)
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	e.RunJobs()

	// Invoice PDF: made once, private, only for its owner.
	inv := tenant.Do(http.MethodGet, "/me/invoices", nil, "").Must(t, http.StatusOK)
	items := inv.Body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("invoices: %s", inv.Raw)
	}
	number := items[0].(map[string]any)["number"].(string)
	pdf := tenant.Do(http.MethodPost, "/me/invoices/pdf", map[string]string{"number": number}, "").Must(t, http.StatusOK)
	if u, _ := pdf.Body["url"].(string); !strings.HasPrefix(u, "https://") {
		t.Fatalf("invoice link: %s", pdf.Raw)
	}
	key := "invoices/" + strings.ReplaceAll(number, "/", "-") + ".pdf"
	body, err := e.Store.Get(context.Background(), "private", key, 10<<20)
	if err != nil || !bytes.HasPrefix(body, []byte("%PDF")) {
		t.Fatalf("invoice PDF not stored: %v", err)
	}
	tenant.Do(http.MethodPost, "/me/invoices/pdf", map[string]string{"number": number}, "").Must(t, http.StatusOK)
	other := signUp(t, e, "tenant", "omar@example.com", "Omar Khan")
	if r := other.Do(http.MethodPost, "/me/invoices/pdf", map[string]string{"number": number}, ""); r.Status != http.StatusNotFound {
		t.Fatalf("another user's invoice: %s", r.Raw)
	}
	if r := tenant.Do(http.MethodPost, "/me/invoices/pdf", map[string]string{"number": "INV-NOPE"}, ""); r.Status != http.StatusNotFound {
		t.Fatalf("unknown invoice: %s", r.Raw)
	}

	// Auto-renew: a plan bought without it cannot turn it on; off is a no-op.
	renew := func(c *apptest.Client, audience string, on bool) *apptest.Response {
		return c.Do(http.MethodPatch, "/me/subscriptions", map[string]any{"audience": audience, "autoRenew": on}, "")
	}
	if r := renew(tenant, "tenant", true); r.Code() != "CONFLICT" {
		t.Fatalf("auto-renew on: %s", r.Raw)
	}
	if r := renew(tenant, "tenant", false).Must(t, http.StatusOK); r.Body["entitlement"].(map[string]any)["autoRenew"] != false {
		t.Fatalf("auto-renew off: %s", r.Raw)
	}
	if r := renew(tenant, "landlord", false); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("unknown audience: %s", r.Raw)
	}
	if r := renew(other, "tenant", false); r.Status != http.StatusNotFound {
		t.Fatalf("auto-renew with no plan: %s", r.Raw)
	}

	// Reconciliation: Omar pays but the app never confirms.
	ensureNumber(t, e, other)
	o := other.Do(http.MethodPost, "/orders", online(map[string]any{"planCode": "tenant7", "billingPincode": "700091"}),
		apptest.Key()).Must(t, http.StatusOK)
	e.Cashfree.Pay(o.Body["id"].(string))
	orderState := func() string {
		var s string
		if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT state FROM billing.orders WHERE id = $1`, o.Body["id"]).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	e.Periodic(billing.ReconcileArgs{})
	if s := orderState(); s != "pending" {
		t.Fatalf("an order under 2 minutes old was reconciled: %s", s)
	}
	e.Advance(3 * time.Minute)
	e.Periodic(billing.ReconcileArgs{})
	if s := orderState(); s != "success" {
		t.Fatalf("reconciled order: %s", s)
	}
	if r := other.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK); r.Body["entitlement"].(map[string]any)["status"] != "active" {
		t.Fatalf("plan after reconciliation: %s", r.Raw)
	}

	// Reminders 3 days and 1 day before the plan ends.
	sub := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK)
	ends, err := time.Parse(time.RFC3339Nano, sub.Body["entitlement"].(map[string]any)["endsAt"].(string))
	if err != nil {
		t.Fatal(err)
	}
	reminders := func(when string) int {
		n := 0
		for _, m := range e.Mail.Sent {
			if m.To == "tina@example.com" && m.Subject == "Your BricksMela plan" && strings.Contains(m.Text, when) {
				n++
			}
		}
		return n
	}
	e.Periodic(billing.RemindArgs{})
	if reminders("in 3 days") != 0 {
		t.Fatal("a reminder a week early")
	}
	// Noon (IST) three days before the last day of the plan.
	y, m, d := ends.In(ist).Date()
	e.Advance(time.Date(y, m, d-3, 12, 0, 0, 0, ist).Sub(e.Clock.Now()))
	e.Periodic(billing.RemindArgs{})
	if reminders("in 3 days") != 1 {
		t.Fatalf("3-day reminder: %+v", e.Mail.Sent)
	}
	// A retried or repeated run the same day sends nothing again (REL-01).
	e.Periodic(billing.RemindArgs{})
	if reminders("in 3 days") != 1 {
		t.Fatalf("the 3-day reminder was sent %d times", reminders("in 3 days"))
	}
	e.Advance(48 * time.Hour)
	e.Periodic(billing.RemindArgs{})
	if reminders("tomorrow") != 1 {
		t.Fatalf("1-day reminder: %+v", e.Mail.Sent)
	}

	// Still active on its last day; ended once it is over.
	e.Advance(24 * time.Hour)
	e.Periodic(billing.ExpireArgs{})
	if r := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK); r.Body["entitlement"].(map[string]any)["status"] != "active" {
		t.Fatalf("plan ended on its last day: %s", r.Raw)
	}
	e.Advance(13 * time.Hour)
	e.Periodic(billing.ExpireArgs{})
	if r := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK); r.Body["entitlement"].(map[string]any)["status"] != "ended" {
		t.Fatalf("expired plan: %s", r.Raw)
	}

	// Google Play notifications are refused until Play is set up.
	if r := e.Client("/v1").Do(http.MethodPost, "/webhooks/google-play", map[string]any{"message": map[string]string{"data": "e30="}}, ""); r.Status != http.StatusServiceUnavailable {
		t.Fatalf("Play notification without set-up: %d %s", r.Status, r.Raw)
	}
}
