package app_test

import (
	"net/http"
	"testing"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/apperr"
)

// TestStaffPermissionComesBeforeValidation covers the ten staff routes that
// have to read the request before their handler can reach its own permission
// check. A staff member without the permission is answered 403 whatever they
// send: not what the form expects (422), not whether the thing exists (404).
//
// Before, those ten routes validated first, so a signed-in staff member
// without the permission could read the validation messages and probe which
// settings and cost items exist.
func TestStaffPermissionComesBeforeValidation(t *testing.T) {
	e := apptest.New(t)
	const someone = "01936b2f-0000-7000-8000-00000000d0c5"
	type call struct {
		method, path string
		body         any
	}
	answer := func(c *apptest.Client, k call) *apptest.Response {
		return c.Do(k.method, k.path, k.body, apptest.Key())
	}
	// Each request is wrong in a way its handler used to report first.
	invalid := []call{
		{http.MethodPost, "/promo", map[string]any{}},
		{http.MethodPatch, "/settings/no.such.setting", map[string]any{"value": 1}},
		{http.MethodPut, "/costs/2026-11/noSuchItem", map[string]any{}},
		{http.MethodPut, "/costs/not-a-month/server", map[string]any{}},
		{http.MethodPost, "/users/" + someone + "/sanction", map[string]any{}},
		{http.MethodPost, "/users/not-an-id/sanction", map[string]any{"sanction": "ban", "reason": "x"}},
		{http.MethodPost, "/content/faq", map[string]any{}},
		{http.MethodPost, "/content/faq", map[string]any{"id": "not-an-id"}},
		{http.MethodPost, "/content/legal", map[string]any{}},
		{http.MethodPost, "/content/word-lists/noSuchList", map[string]any{}},
		{http.MethodPost, "/content/ticket-categories", map[string]any{"items": []any{}}},
		{http.MethodPost, "/content/localities", map[string]any{}},
		{http.MethodPost, "/content/place-requests/not-an-id", map[string]any{"status": "added"}},
		{http.MethodPost, "/content/place-requests/" + someone, map[string]any{}},
	}

	// A staff member with no permission at all learns nothing.
	clerk := staff(t, e, "clerk@bricksmela.com", "Clerk", false, nil).c
	for _, k := range invalid {
		if res := answer(clerk, k); res.Status != http.StatusForbidden || res.Code() != string(apperr.Forbidden) {
			t.Errorf("%s %s without the permission: %d %s, want 403", k.method, k.path, res.Status, res.Raw)
		}
	}
	// Nor does one whose permissions are for other things.
	viewer := staff(t, e, "viewer@bricksmela.com", "Viewer", false, map[string][]string{
		"content": {"view"}, "settings": {"view"}, "users": {"view"}, "promoCodes": {"view"}, "refunds": {"view", "approve"}}).c
	for _, k := range invalid {
		if res := answer(viewer, k); res.Status != http.StatusForbidden {
			t.Errorf("%s %s with view permissions only: %d %s, want 403", k.method, k.path, res.Status, res.Raw)
		}
	}

	// Where the permission depends on what is asked, the exact one is
	// checked before the request is validated: an editor who may not create
	// is refused a new entry, and told what is wrong with an edit.
	editor := staff(t, e, "editor@bricksmela.com", "Editor", false, map[string][]string{"content": {"edit"}}).c
	for _, k := range []call{
		{http.MethodPost, "/content/faq", map[string]any{}},
		{http.MethodPost, "/content/localities", map[string]any{}},
	} {
		if res := answer(editor, k); res.Status != http.StatusForbidden {
			t.Errorf("%s %s (a new entry) with edit but not create: %d %s, want 403", k.method, k.path, res.Status, res.Raw)
		}
		k.body = map[string]any{"id": someone}
		if res := answer(editor, k); res.Status != http.StatusUnprocessableEntity {
			t.Errorf("%s %s (an edit, incomplete) with edit: %d %s, want 422", k.method, k.path, res.Status, res.Raw)
		}
	}
	// Support may suspend but not ban.
	support := staff(t, e, "support@bricksmela.com", "Support", false, map[string][]string{"users": {"edit"}}).c
	sanction := "/users/" + someone + "/sanction"
	if res := support.Do(http.MethodPost, sanction, map[string]any{"sanction": "ban"}, apptest.Key()); res.Status != http.StatusForbidden {
		t.Errorf("a ban without a reason by staff who may not ban: %d %s, want 403", res.Status, res.Raw)
	}
	if res := support.Do(http.MethodPost, sanction, map[string]any{"sanction": "suspend7Days"}, apptest.Key()); res.Status != http.StatusUnprocessableEntity {
		t.Errorf("a suspension without a reason by staff who may suspend: %d %s, want 422", res.Status, res.Raw)
	}

	// A staff member who holds the permission is still told what is wrong.
	holder := staff(t, e, "holder@bricksmela.com", "Holder", false, map[string][]string{
		"content": {"create", "edit", "approve"}, "settings": {"edit"}, "users": {"edit", "delete"}, "promoCodes": {"create"}}).c
	for _, k := range []struct {
		call
		want int
	}{
		{call{http.MethodPost, "/promo", map[string]any{}}, http.StatusUnprocessableEntity},
		{call{http.MethodPatch, "/settings/no.such.setting", map[string]any{"value": 1}}, http.StatusNotFound},
		{call{http.MethodPut, "/costs/2026-11/noSuchItem", map[string]any{}}, http.StatusNotFound},
		{call{http.MethodPost, sanction, map[string]any{}}, http.StatusUnprocessableEntity},
		{call{http.MethodPost, "/content/faq", map[string]any{}}, http.StatusUnprocessableEntity},
		{call{http.MethodPost, "/content/legal", map[string]any{}}, http.StatusUnprocessableEntity},
		{call{http.MethodPost, "/content/word-lists/noSuchList", map[string]any{}}, http.StatusNotFound},
		{call{http.MethodPost, "/content/localities", map[string]any{}}, http.StatusUnprocessableEntity},
		{call{http.MethodPost, "/content/place-requests/" + someone, map[string]any{}}, http.StatusUnprocessableEntity},
	} {
		if res := answer(holder, k.call); res.Status != k.want {
			t.Errorf("%s %s with the permission: %d %s, want %d", k.method, k.path, res.Status, res.Raw, k.want)
		}
	}
}
