package app_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/secure"
	"bricksmela/backend/internal/platform/settings"
)

// TestStaffCannotGrantMoreThanTheyHold covers section 3.4 (least privilege):
// an Admin who manages staff can pass on the permissions they hold, never
// more - not to their own account and not to a new or another one.
func TestStaffCannotGrantMoreThanTheyHold(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	manager := staff(t, e, "manager@bricksmela.com", "Mala Sen", false,
		map[string][]string{"staff": {"view", "create", "edit"}, "moderation": {"view"}})
	staff(t, e, "mod@bricksmela.com", "Mita Bose", false, map[string][]string{"moderation": {"view", "approve"}})
	managerID, modID := staffID(t, e, "manager@bricksmela.com"), staffID(t, e, "mod@bricksmela.com")
	permissions := func(id string) map[string][]string {
		t.Helper()
		var raw []byte
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT permissions FROM admin.staff WHERE id = $1`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		out := map[string][]string{}
		_ = json.Unmarshal(raw, &out)
		return out
	}
	save := func(by *staffLogin, body map[string]any) *apptest.Response {
		body["totp"] = by.totp(e)
		return by.c.Do(http.MethodPost, "/staff", body, "")
	}
	own := map[string][]string{"staff": {"view", "create", "edit"}, "moderation": {"view"}}

	// Their own account: no new permission.
	grab := map[string][]string{"staff": {"view", "create", "edit"}, "moderation": {"view"}, "refunds": {"view", "approve"}, "prices": {"edit"}}
	if r := save(manager, map[string]any{"id": managerID, "name": "Mala Sen", "permissions": grab}); r.Status != http.StatusForbidden {
		t.Fatalf("an Admin gave their own account refund and price permissions: %d %s", r.Status, r.Raw)
	}
	if got := permissions(managerID); len(got["refunds"]) != 0 || len(got["prices"]) != 0 {
		t.Fatalf("permissions after the refused change: %v", got)
	}
	// A new account: only what the creator holds.
	if r := save(manager, map[string]any{"name": "Second Account", "email": "second@bricksmela.com",
		"permissions": map[string][]string{"refunds": {"approve"}}}); r.Status != http.StatusForbidden {
		t.Fatalf("an Admin created an account with a permission they lack: %d %s", r.Status, r.Raw)
	}
	var made int
	_ = e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM admin.staff WHERE lower(email) = 'second@bricksmela.com'`).Scan(&made)
	if made != 0 {
		t.Fatal("the refused account was created")
	}
	save(manager, map[string]any{"name": "Help Desk", "email": "help@bricksmela.com",
		"permissions": map[string][]string{"moderation": {"view"}}}).Must(t, http.StatusNoContent)
	// Another Admin: nothing the acting Admin lacks is added, but what the
	// other Admin already has may stay while their name is changed.
	if r := save(manager, map[string]any{"id": modID, "name": "Mita Bose",
		"permissions": map[string][]string{"moderation": {"view", "approve"}, "prices": {"edit"}}}); r.Status != http.StatusForbidden {
		t.Fatalf("an Admin gave another account a permission they lack: %d %s", r.Status, r.Raw)
	}
	save(manager, map[string]any{"id": modID, "name": "Mita Basu", "permissions": map[string][]string{"moderation": {"view", "approve"}}}).
		Must(t, http.StatusNoContent)
	if got := permissions(modID); len(got["moderation"]) != 2 || len(got["prices"]) != 0 {
		t.Fatalf("the other Admin's permissions: %v", got)
	}
	// Their own name, with the permissions unchanged, is still theirs to edit.
	save(manager, map[string]any{"id": managerID, "name": "Mala Sengupta", "permissions": own}).Must(t, http.StatusNoContent)
	// The Super Admin grants anything.
	save(super, map[string]any{"id": managerID, "name": "Mala Sengupta", "permissions": grab}).Must(t, http.StatusNoContent)
	if got := permissions(managerID); len(got["refunds"]) != 2 {
		t.Fatalf("the Super Admin's grant: %v", got)
	}
}

// TestStaffAuthenticatorLockout covers guessing the authenticator code with a
// stolen password: wrong codes are counted per account across sign-in
// attempts, and the account's sign-in is locked for 15 minutes after ten.
func TestStaffAuthenticatorLockout(t *testing.T) {
	e := apptest.New(t)
	s := staff(t, e, "mod@bricksmela.com", "Mita Bose", false, map[string][]string{"moderation": {"view"}})
	c := e.Client("/admin/v1")
	challenge := func() string {
		t.Helper()
		return c.Do(http.MethodPost, "/auth/login", map[string]string{"email": "mod@bricksmela.com", "password": s.password}, "").
			Must(t, http.StatusOK).Body["challenge"].(string)
	}
	wrong := func() string {
		code := "000000"
		for _, d := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
			if secure.TOTP(s.secret, e.Clock.Now().Add(d)) == code {
				code = "000001"
			}
		}
		return code
	}
	verify := func(ch, code string) *apptest.Response {
		return c.Do(http.MethodPost, "/auth/totp", map[string]string{"challenge": ch, "code": code}, "")
	}
	// Two sign-ins, five wrong codes each.
	for range 2 {
		ch := challenge()
		for i := range 5 {
			if r := verify(ch, wrong()); r.Code() != "INVALID_CODE" {
				t.Fatalf("wrong code %d: %d %s", i+1, r.Status, r.Raw)
			}
		}
	}
	// Even the right code is refused now, on a new sign-in.
	e.Advance(31 * time.Second)
	if r := verify(challenge(), secure.TOTP(s.secret, e.Clock.Now())); r.Status != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Fatalf("sign-in after ten wrong codes: %d %s", r.Status, r.Raw)
	}
	// After the lock the account signs in as usual.
	e.Advance(16 * time.Minute)
	verify(challenge(), secure.TOTP(s.secret, e.Clock.Now())).Must(t, http.StatusOK)

	// A few wrong codes followed by a right one do not add up towards a lock.
	for range 3 {
		e.Advance(31 * time.Second)
		ch := challenge()
		for range 4 {
			verify(ch, wrong())
		}
		verify(ch, secure.TOTP(s.secret, e.Clock.Now())).Must(t, http.StatusOK)
	}
}

// TestCompareCountsAsDetailViews covers BR-28: comparing shows full details,
// so it is counted for fair use like the details page and cannot be used to
// read past the daily limit.
func TestCompareCountsAsDetailViews(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	verifyWhatsApp(t, e, tenant, "9123456780")
	buy(t, e, tenant, "tenant7")
	e.Set(settings.FairDetailViews, 10)
	for i := range 10 {
		if r := tenant.Do(http.MethodGet, "/me/compare?ids="+id, nil, "").Must(t, http.StatusOK); len(r.Body["items"].([]any)) != 1 {
			t.Fatalf("compare %d: %s", i+1, r.Raw)
		}
	}
	if r := tenant.Do(http.MethodGet, "/me/compare?ids="+id, nil, ""); r.Code() != "FAIR_USE_EXCEEDED" {
		t.Fatalf("compare past the daily fair-use limit: %d %s", r.Status, r.Raw)
	}
	if r := tenant.Do(http.MethodGet, "/listings/"+id, nil, ""); r.Code() != "FAIR_USE_EXCEEDED" {
		t.Fatalf("details after the limit was used up by compare: %d %s", r.Status, r.Raw)
	}
}

// TestHiddenReviewStaysHiddenWhenEdited covers moderation of reviews: a
// review or a reply that was hidden does not become public again because its
// author saved it once more. The new text waits for staff.
func TestHiddenReviewStaysHiddenWhenEdited(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	ctx := context.Background()
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	verifyWhatsApp(t, e, tenant, "9123456780")
	buy(t, e, tenant, "tenant7")
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "consent": true}, apptest.Key()).Must(t, http.StatusOK)
	rid := tenant.Do(http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": 1, "text": "Not as shown."}, "").
		Must(t, http.StatusOK).Body["id"].(string)
	owner.Do(http.MethodPost, "/reviews/"+rid+"/reply", map[string]string{"text": "Please call us."}, "").Must(t, http.StatusOK)
	states := func() (review, reply string) {
		t.Helper()
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT status, reply_status FROM engagement.reviews WHERE id = $1`, rid).Scan(&review, &reply); err != nil {
			t.Fatal(err)
		}
		return
	}
	if review, reply := states(); review != "visible" || reply != "visible" {
		t.Fatalf("new review %s, reply %s", review, reply)
	}
	// Staff hide both.
	if _, err := e.App.D.Pool.Exec(ctx, `UPDATE engagement.reviews SET status = 'hidden', reply_status = 'hidden' WHERE id = $1`, rid); err != nil {
		t.Fatal(err)
	}
	tenant.Do(http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": 1, "text": "Still not as shown."}, "").Must(t, http.StatusOK)
	owner.Do(http.MethodPost, "/reviews/"+rid+"/reply", map[string]string{"text": "Please call us again."}, "").Must(t, http.StatusOK)
	if review, reply := states(); review != "flagged" || reply != "flagged" {
		t.Fatalf("after the authors saved again: review %s, reply %s; want both waiting for staff", review, reply)
	}
	// Other people still do not see it.
	other := signUp(t, e, "tenant", "omar@example.com", "Omar Khan")
	verifyWhatsApp(t, e, other, "9123456781")
	buy(t, e, other, "tenant7")
	full := other.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	if full.Body["access"] != "full" || strings.Contains(string(full.Raw), "not as shown") || strings.Contains(string(full.Raw), "Please call us") {
		t.Fatalf("a hidden review or reply is public again: %s", full.Raw)
	}
}
