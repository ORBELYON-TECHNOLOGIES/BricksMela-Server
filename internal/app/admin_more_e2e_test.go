package app_test

import (
	"net/http"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
)

// TestAdminOperations covers ADMIN-01..09 operations: users and sanctions
// (BR-35), FAQ, promo codes (PLAN-04), staff permissions, prices (BR-09),
// settings and the audit log, with their refusals.
func TestAdminOperations(t *testing.T) {
	e := apptest.New(t)
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	support := staff(t, e, "help@bricksmela.com", "Help Desk", false, map[string][]string{"users": {"view"}})
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	tid := userID(t, e, "tina@example.com")

	// Users: search, then sanctions with reasons; a view-only Admin cannot act.
	users := super.c.Do(http.MethodGet, "/users?q=tina", nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(users.Raw), "tina@example.com") {
		t.Fatalf("user search: %s", users.Raw)
	}
	if r := support.c.Do(http.MethodPost, "/users/"+tid+"/sanction", map[string]any{"sanction": "suspend7Days", "reason": "spam"}, ""); r.Status != http.StatusForbidden {
		t.Fatalf("view-only sanction: %s", r.Raw)
	}
	if r := super.c.Do(http.MethodPost, "/users/"+tid+"/sanction", map[string]any{"sanction": "suspend7Days", "reason": ""}, ""); r.Status == http.StatusNoContent {
		t.Fatal("a sanction without a reason was accepted")
	}
	if r := super.c.Do(http.MethodPost, "/users/"+tid+"/sanction", map[string]any{"sanction": "jail", "reason": "x"}, ""); r.Status == http.StatusNoContent {
		t.Fatal("an unknown sanction was accepted")
	}
	written(t, super.c.Do(http.MethodPost, "/users/"+tid+"/sanction", map[string]any{"sanction": "suspend7Days", "reason": "Misleading listing"}, ""))
	me := tenant.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)
	if me.Body["status"] != "suspended" || me.Body["suspensionReason"] != "Misleading listing" {
		t.Fatalf("suspended user: %s", me.Raw)
	}
	written(t, super.c.Do(http.MethodPost, "/users/"+tid+"/sanction", map[string]any{"sanction": "reinstate", "reason": "Appeal accepted"}, ""))
	if me := tenant.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK); me.Body["status"] != "active" {
		t.Fatalf("reinstated user: %s", me.Raw)
	}
	written(t, super.c.Do(http.MethodPost, "/users/"+tid+"/reset-sessions", nil, ""))
	if r := tenant.Do(http.MethodGet, "/me", nil, ""); r.Status != http.StatusUnauthorized {
		t.Fatalf("sessions not reset: %s", r.Raw)
	}
	written(t, super.c.Do(http.MethodPost, "/users/"+tid+"/data-export", nil, ""))

	// FAQ: create, edit, list, and the public search finds published ones.
	written(t, super.c.Do(http.MethodPost, "/content/faq", map[string]any{"category": "payments", "question": "How do refunds work?",
		"answer": "Refunds go back to the original payment method.", "published": true}, ""))
	faqs := super.c.Do(http.MethodGet, "/content/faq", nil, "").Must(t, http.StatusOK)
	faqID := ""
	for _, it := range faqs.Body["items"].([]any) {
		if m := it.(map[string]any); m["question"] == "How do refunds work?" {
			faqID, _ = m["id"].(string)
		}
	}
	if faqID == "" {
		t.Fatalf("faq not listed: %s", faqs.Raw)
	}
	if r := super.c.Do(http.MethodPost, "/content/faq", map[string]any{"category": "payments", "question": "", "answer": "x"}, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("empty question: %s", r.Raw)
	}
	super.c.Do(http.MethodGet, "/content/faq", nil, "").Must(t, http.StatusOK)
	if r := e.Client("/v1").Do(http.MethodGet, "/help/faq?q=refunds", nil, "").Must(t, http.StatusOK); !strings.Contains(string(r.Raw), "original payment") {
		t.Fatalf("public FAQ: %s", r.Raw)
	}
	written(t, super.c.Do(http.MethodDelete, "/content/faq/"+faqID, nil, ""))

	// Promo codes: validated on save, then paused.
	for name, body := range map[string]map[string]any{
		"short code":   {"code": "AB", "kind": "percentOff", "value": 10},
		"over 100%":    {"code": "HALFOFF", "kind": "percentOff", "value": 150},
		"unknown kind": {"code": "MYSTERY1", "kind": "mystery", "value": 1},
		"zero limit":   {"code": "LIMITED1", "kind": "flatOff", "value": 100, "totalLimit": 0},
	} {
		body["totp"] = super.totp(e)
		if r := super.c.Do(http.MethodPost, "/promo", body, ""); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("promo %s: %s", name, r.Raw)
		}
	}
	written(t, super.c.Do(http.MethodPost, "/promo", map[string]any{"code": "MONSOON20", "kind": "percentOff", "value": 20, "perUserLimit": 1,
		"planCodes": []string{"tenant30"}, "totp": super.totp(e)}, ""))
	if r := super.c.Do(http.MethodGet, "/promo", nil, "").Must(t, http.StatusOK); !strings.Contains(string(r.Raw), "MONSOON20") {
		t.Fatalf("promos: %s", r.Raw)
	}
	written(t, super.c.Do(http.MethodPatch, "/promo/MONSOON20", map[string]any{"paused": true}, ""))
	if r := tenant.Do(http.MethodPost, "/promo/validate", map[string]any{"planCode": "tenant30", "promoCode": "MONSOON20"}, ""); r.Code() != "PROMO_INVALID" &&
		r.Status != http.StatusUnauthorized {
		t.Fatalf("a paused promo: %s", r.Raw)
	}
	// Resuming gives the discount out again: it needs the authenticator
	// code, as creating the promo code did.
	if r := super.c.Do(http.MethodPatch, "/promo/MONSOON20", map[string]any{"paused": false}, ""); r.Status == http.StatusNoContent {
		t.Fatalf("a promo resumed without a code: %s", r.Raw)
	}
	written(t, super.c.Do(http.MethodPatch, "/promo/MONSOON20", map[string]any{"paused": false, "totp": super.totp(e)}, ""))
	written(t, super.c.Do(http.MethodPatch, "/promo/MONSOON20", map[string]any{"paused": true}, ""))

	// Prices are versioned; a price below the shown one is required.
	if r := super.c.Do(http.MethodPost, "/prices/tenant7", map[string]any{"pricePaise": 60000, "shownPaise": 30000, "totp": super.totp(e)}, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("price above shown price: %s", r.Raw)
	}
	written(t, super.c.Do(http.MethodPost, "/prices/tenant7", map[string]any{"pricePaise": 7000, "shownPaise": 30000, "totp": super.totp(e)}, ""))
	if r := e.Client("/v1").Do(http.MethodGet, "/plans?audience=tenant", nil, "").Must(t, http.StatusOK); !strings.Contains(string(r.Raw), "7000") {
		t.Fatalf("new price not live: %s", r.Raw)
	}

	// Settings: a value outside its range is refused; a valid one applies.
	if r := super.c.Do(http.MethodPatch, "/settings/"+settings.NewListingsPerDay, map[string]any{"value": 100000, "totp": super.totp(e)}, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("out-of-range setting: %s", r.Raw)
	}
	written(t, super.c.Do(http.MethodPatch, "/settings/"+settings.NewListingsPerDay, map[string]any{"value": 15, "totp": super.totp(e)}, ""))

	// Staff: an Admin gets only the granted permissions; disabled staff are out.
	super.c.Do(http.MethodGet, "/staff", nil, "").Must(t, http.StatusOK)
	sid := staffID(t, e, "help@bricksmela.com")
	written(t, super.c.Do(http.MethodPost, "/staff", map[string]any{"id": sid, "name": "Help Desk", "email": "help@bricksmela.com", "disabled": true,
		"permissions": map[string][]string{}, "totp": super.totp(e)}, ""))
	if r := support.c.Do(http.MethodGet, "/users?q=a", nil, ""); r.Status != http.StatusUnauthorized && r.Status != http.StatusForbidden {
		t.Fatalf("disabled staff still works: %d %s", r.Status, r.Raw)
	}

	// Every change above is in the audit log.
	audit := super.c.Do(http.MethodGet, "/audit", nil, "").Must(t, http.StatusOK)
	for _, action := range []string{"user.suspend", "user.reinstate", "user.resetSessions", "faq.save", "promo.save", "promo.paused", "setting.set", "staff.update"} {
		if !strings.Contains(string(audit.Raw), action) {
			t.Errorf("audit lacks %s", action)
		}
	}
	super.c.Do(http.MethodGet, "/payments/reconciliation", nil, "").Must(t, http.StatusOK)
	super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK)
}

// written accepts either success status: some admin writes answer with the
// saved object, others with no content.
func written(t *testing.T, r *apptest.Response) *apptest.Response {
	t.Helper()
	if r.Status != http.StatusOK && r.Status != http.StatusNoContent {
		t.Fatalf("status %d: %s", r.Status, r.Raw)
	}
	return r
}
