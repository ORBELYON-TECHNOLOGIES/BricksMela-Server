package app_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// signUp creates an account with an email code and returns a signed-in client.
func signUp(t *testing.T, e *apptest.Env, role, email, name string) *apptest.Client {
	t.Helper()
	c := e.Client("/v1")
	form := map[string]any{"purpose": "signUp", "role": role, "email": email, "fullName": name,
		"ageConfirmed": true, "termsAccepted": true, "promoConsent": false}
	c.Do(http.MethodPost, "/auth/email/otp", form, apptest.Key()).Must(t, http.StatusNoContent)
	code := e.Mail.Code(strings.ToLower(email))
	if code == "" {
		t.Fatal("no sign-up code was emailed")
	}
	delete(form, "purpose")
	form["code"] = code
	res := c.Do(http.MethodPost, "/auth/email/verify", form, "").Must(t, http.StatusOK)
	c.Access, _ = res.Body["accessToken"].(string)
	c.Refresh, _ = res.Body["refreshToken"].(string)
	if c.Access == "" || c.Refresh == "" {
		t.Fatalf("no tokens: %s", res.Raw)
	}
	return c
}

func TestSignUpSignInAndSessions(t *testing.T) {
	e := apptest.New(t)
	c := signUp(t, e, "tenant", "Asha.Kumar@Example.com", "Asha  Kumar")

	me := c.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)
	if me.Body["email"] != "asha.kumar@example.com" || me.Body["fullName"] != "Asha Kumar" || me.Body["role"] != "tenant" {
		t.Fatalf("me: %s", me.Raw)
	}
	if me.Body["whatsappVerified"] != false || me.Body["hasPassword"] != false {
		t.Fatalf("me flags: %s", me.Raw)
	}

	// The same email cannot sign up again (one email = one account). The
	// request is answered like any other, and the owner of the email is
	// told by email that the account exists; no code is sent.
	e.Advance(61 * time.Second)
	before := e.Mail.Code("asha.kumar@example.com")
	second := map[string]any{"role": "owner", "email": "asha.kumar@example.com", "fullName": "Asha K", "ageConfirmed": true, "termsAccepted": true}
	second["purpose"] = "signUp"
	e.Client("/v1").Do(http.MethodPost, "/auth/email/otp", second, apptest.Key()).Must(t, http.StatusNoContent)
	if e.Mail.Count("You already have a BricksMela account") != 1 || e.Mail.Code("asha.kumar@example.com") != before {
		t.Fatal("a second sign-up for the email: the owner was not told, or a code was sent")
	}
	delete(second, "purpose")
	second["code"] = before
	if r := e.Client("/v1").Do(http.MethodPost, "/auth/email/verify", second, ""); r.Code() != "INVALID_CODE" {
		t.Fatalf("a second account for the email: %d %s", r.Status, r.Raw)
	}

	// Refresh rotates; presenting the old token again revokes the session.
	old := c.Refresh
	r1 := c.Do(http.MethodPost, "/auth/refresh", map[string]string{"refreshToken": old}, "").Must(t, http.StatusOK)
	fresh := r1.Body["refreshToken"].(string)
	if fresh == old {
		t.Fatal("refresh token was not rotated")
	}
	c.Do(http.MethodPost, "/auth/refresh", map[string]string{"refreshToken": old}, "").Must(t, http.StatusUnauthorized)
	c.Do(http.MethodPost, "/auth/refresh", map[string]string{"refreshToken": fresh}, "").Must(t, http.StatusUnauthorized)
	// The revoked session's access token stops working at once.
	c.Access = r1.Body["accessToken"].(string)
	c.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusUnauthorized)

	// Sign in again with an email code; a wrong code is refused.
	s := e.Client("/v1")
	s.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signIn", "email": "asha.kumar@example.com"}, apptest.Key()).
		Must(t, http.StatusNoContent)
	code := e.Mail.Code("asha.kumar@example.com")
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	if res := s.Do(http.MethodPost, "/auth/email/verify", map[string]any{"email": "asha.kumar@example.com", "code": wrong}, ""); res.Code() != "INVALID_CODE" {
		t.Fatalf("wrong code: %s", res.Raw)
	}
	res := s.Do(http.MethodPost, "/auth/email/verify", map[string]any{"email": "asha.kumar@example.com", "code": code}, "").Must(t, http.StatusOK)
	s.Access = res.Body["accessToken"].(string)
	s.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)
	// A code works once.
	if res := e.Client("/v1").Do(http.MethodPost, "/auth/email/verify", map[string]any{"email": "asha.kumar@example.com", "code": code}, ""); res.Code() != "INVALID_CODE" {
		t.Fatalf("reused code: %s", res.Raw)
	}

	// Sign-in codes for unknown emails are not sent, and the answer is the same.
	e.Client("/v1").Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signIn", "email": "nobody@example.com"}, apptest.Key()).
		Must(t, http.StatusNoContent)
	if e.Mail.Code("nobody@example.com") != "" {
		t.Fatal("a code was sent to an unknown email")
	}

	// Sign out.
	s.Do(http.MethodPost, "/auth/logout", map[string]any{"allDevices": false}, "").Must(t, http.StatusNoContent)
	s.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusUnauthorized)
}

func TestPasswordSignUpLoginAndLockout(t *testing.T) {
	e := apptest.New(t)
	c := e.Client("/v1")
	form := map[string]any{"purpose": "signUp", "role": "owner", "email": "ravi@example.com", "fullName": "Ravi Shankar",
		"ageConfirmed": true, "termsAccepted": true}
	c.Do(http.MethodPost, "/auth/email/otp", form, apptest.Key()).Must(t, http.StatusNoContent)
	delete(form, "purpose")
	form["code"] = e.Mail.Code("ravi@example.com")
	form["password"] = "password123"
	if res := c.Do(http.MethodPost, "/auth/password/signup", form, ""); res.Code() != "WEAK_PASSWORD" {
		t.Fatalf("common password accepted: %s", res.Raw)
	}
	form["password"] = "Monsoon-Lantern-42"
	c.Do(http.MethodPost, "/auth/password/signup", form, "").Must(t, http.StatusOK)

	login := func(pw string) *apptest.Response {
		return e.Client("/v1").Do(http.MethodPost, "/auth/password/login", map[string]string{"email": "RAVI@example.com", "password": pw}, "")
	}
	login("Monsoon-Lantern-42").Must(t, http.StatusOK)
	for range 10 {
		if res := login("wrong-password"); res.Status != http.StatusUnauthorized {
			t.Fatalf("wrong password: %s", res.Raw)
		}
	}
	// Locked for 15 minutes, even with the right password.
	if res := login("Monsoon-Lantern-42"); res.Status != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" {
		t.Fatalf("lockout: %d %s", res.Status, res.Raw)
	}
	e.Advance(16 * 60e9)
	login("Monsoon-Lantern-42").Must(t, http.StatusOK)
}

func TestDeviceLimitSignsOutOldest(t *testing.T) {
	e := apptest.New(t)
	first := signUp(t, e, "tenant", "meera@example.com", "Meera Das")
	devices := []*apptest.Client{first}
	for range 2 {
		c := e.Client("/v1")
		c.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signIn", "email": "meera@example.com"}, apptest.Key()).
			Must(t, http.StatusNoContent)
		e.Advance(61e9) // resend after 60 seconds
		res := c.Do(http.MethodPost, "/auth/email/verify", map[string]any{"email": "meera@example.com", "code": e.Mail.Code("meera@example.com")}, "")
		res.Must(t, http.StatusOK)
		c.Access = res.Body["accessToken"].(string)
		devices = append(devices, c)
	}
	// At most 2 devices: the first one was signed out.
	devices[0].Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusUnauthorized)
	devices[1].Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)
	devices[2].Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)
}

func TestErrorFormatAndValidation(t *testing.T) {
	e := apptest.New(t)
	c := e.Client("/v1")
	res := c.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signUp", "role": "admin", "email": "x",
		"fullName": "", "ageConfirmed": false, "termsAccepted": false}, apptest.Key())
	if res.Status != http.StatusUnprocessableEntity || res.Code() != "VALIDATION_ERROR" {
		t.Fatalf("validation: %d %s", res.Status, res.Raw)
	}
	fields := res.Body["error"].(map[string]any)["fields"].(map[string]any)
	for _, f := range []string{"role", "email", "fullName", "ageConfirmed", "termsAccepted"} {
		if fields[f] == nil {
			t.Errorf("field %s not reported", f)
		}
	}
	if res.Body["error"].(map[string]any)["requestId"] == "" {
		t.Error("no request ID")
	}
	// Unknown routes and bad tokens use the same format.
	if r := c.Do(http.MethodGet, "/nope", nil, ""); r.Status != http.StatusNotFound || r.Code() != "NOT_FOUND" {
		t.Fatalf("404: %s", r.Raw)
	}
	c.Access = "v4.public.garbage"
	if r := c.Do(http.MethodGet, "/me", nil, ""); r.Code() != "UNAUTHORIZED" {
		t.Fatalf("bad token: %s", r.Raw)
	}
	// A staff token is never accepted by the app API, and an app token never by staff.
	u := signUp(t, e, "tenant", "neel@example.com", "Neel Roy")
	staff := e.Client("/admin/v1")
	staff.Access = u.Access
	staff.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusUnauthorized)
}
