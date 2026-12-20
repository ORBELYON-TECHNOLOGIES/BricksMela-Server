package app_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// TestTicketCategories covers ticket categories edited without a release
// (section 21): the app reads them from the server, a ticket can only use an
// offered one, staff rename, add, reorder and switch them off, and 'Other'
// always stays (emailed tickets use it).
func TestTicketCategories(t *testing.T) {
	e := apptest.New(t)
	web := e.Client("/v1")
	codes := func() []string {
		t.Helper()
		var out []string
		for _, it := range web.Do(http.MethodGet, "/support/categories", nil, "").Must(t, http.StatusOK).Body["items"].([]any) {
			out = append(out, it.(map[string]any)["code"].(string))
		}
		return out
	}
	if got := strings.Join(codes(), ","); got != "account,payment,listing,reportFollowUp,technical,other" {
		t.Fatalf("launch categories: %s", got)
	}

	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	ticket := func(category string) *apptest.Response {
		return tenant.Do(http.MethodPost, "/support/tickets", map[string]any{"category": category, "message": "Help please."}, apptest.Key())
	}
	first := ticket("payment").Must(t, http.StatusOK)
	if first.Body["categoryLabel"] != "Payment / refund" {
		t.Fatalf("ticket label: %s", first.Raw)
	}

	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	viewer := staff(t, e, "help@bricksmela.com", "Help Desk", false, map[string][]string{"content": {"view"}})
	all := super.c.Do(http.MethodGet, "/content/ticket-categories", nil, "").Must(t, http.StatusOK)
	if n := len(all.Body["items"].([]any)); n != 6 {
		t.Fatalf("staff list: %s", all.Raw)
	}
	save := func(c *apptest.Client, items []map[string]any) *apptest.Response {
		return c.Do(http.MethodPost, "/content/ticket-categories", map[string]any{"items": items}, "")
	}
	cat := func(code, label string, active bool) map[string]any {
		return map[string]any{"code": code, "label": label, "active": active}
	}
	many := make([]map[string]any, 31)
	for i := range many {
		many[i] = cat(fmt.Sprintf("topic%d", i), "Label", true) // valid and unique, just one too many
	}
	for name, items := range map[string][]map[string]any{
		"empty list":     {},
		"too many":       many,
		"bad code":       {cat("Pay ment", "Payment", true)},
		"code too long":  {cat("p"+strings.Repeat("a", 40), "Payment", true)},
		"no label":       {cat("safety", "  ", true)},
		"long label":     {cat("safety", strings.Repeat("l", 61), true)},
		"duplicate code": {cat("safety", "Safety", true), cat("Safety", "Safety again", true)},
		"other off":      {cat("other", "Other", false)},
	} {
		if r := save(super.c, items); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("%s: %s", name, r.Raw)
		}
	}
	if r := save(viewer.c, []map[string]any{cat("safety", "Safety", true)}); r.Status != http.StatusForbidden {
		t.Fatalf("saved with view permission only: %s", r.Raw)
	}

	// Rename, add, switch off and reorder in one save.
	save(super.c, []map[string]any{
		cat("payment", " Payments  and refunds ", true),
		cat("safety", "Safety concern", true),
		cat("account", "Account", true),
		cat("listing", "Listing", true),
		cat("reportFollowUp", "Report follow-up", true),
		cat("technical", "Technical problem", false),
		cat("other", "Other", true),
	}).Must(t, http.StatusNoContent)
	if got := strings.Join(codes(), ","); got != "payment,safety,account,listing,reportFollowUp,other" {
		t.Fatalf("after editing: %s", got)
	}
	if r := ticket("technical"); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("a switched-off category was accepted: %s", r.Raw)
	}
	if r := ticket("safety").Must(t, http.StatusOK); r.Body["categoryLabel"] != "Safety concern" {
		t.Fatalf("new category: %s", r.Raw)
	}
	// Existing tickets show the current label, for the user and for staff.
	mine := tenant.Do(http.MethodGet, "/support/tickets", nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(mine.Raw), `"categoryLabel":"Payments and refunds"`) {
		t.Fatalf("user's tickets: %s", mine.Raw)
	}
	if r := super.c.Do(http.MethodGet, "/tickets", nil, "").Must(t, http.StatusOK); !strings.Contains(string(r.Raw), "Safety concern") {
		t.Fatalf("staff tickets: %s", r.Raw)
	}
	if r := viewer.c.Do(http.MethodGet, "/content/ticket-categories", nil, "").Must(t, http.StatusOK); len(r.Body["items"].([]any)) != 7 {
		t.Fatalf("staff list keeps inactive categories: %s", r.Raw)
	}
	if r := super.c.Do(http.MethodGet, "/audit?q=ticketCategories", nil, "").Must(t, http.StatusOK); len(r.Body["items"].([]any)) != 1 {
		t.Fatalf("audit: %s", r.Raw)
	}
}
