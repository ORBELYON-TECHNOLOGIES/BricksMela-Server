package app_test

import (
	"net/http"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// TestCodeRequestsDoNotRevealAnAccount covers what a stranger learns by
// asking for a code: the answers are the same for an email with an account
// and for one without, the first time and when asking again too soon.
//
// Before, a sign-up for a registered email was answered EMAIL_IN_USE, and a
// second sign-in request too soon was refused only for a registered email.
func TestCodeRequestsDoNotRevealAnAccount(t *testing.T) {
	e := apptest.New(t)
	signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	ask := func(purpose, email string) int {
		body := map[string]any{"purpose": purpose, "email": email}
		if purpose == "signUp" {
			body["role"], body["fullName"], body["ageConfirmed"], body["termsAccepted"] = "tenant", "Some Name", true, true
		}
		return e.Client("/v1").Do(http.MethodPost, "/auth/email/otp", body, apptest.Key()).Status
	}
	for _, purpose := range []string{"signUp", "signIn", "passwordReset"} {
		// A fresh hour: each email may be sent five codes an hour.
		e.Advance(61 * time.Minute)
		known := []int{ask(purpose, "tara@example.com"), ask(purpose, "tara@example.com")}
		unknown := []int{ask(purpose, "nobody@example.com"), ask(purpose, "nobody@example.com")}
		if known[0] != http.StatusNoContent || known[1] != http.StatusTooManyRequests || known[0] != unknown[0] || known[1] != unknown[1] {
			t.Fatalf("%s: with an account %v, without %v", purpose, known, unknown)
		}
	}
	// Codes went only where they can be used.
	if e.Mail.Code("nobody@example.com") == "" {
		t.Fatal("no sign-up code for a new email")
	}
	if n := e.Mail.Count("You already have a BricksMela account"); n != 1 {
		t.Fatalf("notices to the owner of the registered email: %d", n)
	}
	for _, m := range e.Mail.Sent {
		if m.To == "nobody@example.com" && m.Subject != "Your BricksMela sign-up code" {
			t.Fatalf("an email without an account was sent %q", m.Subject)
		}
	}
}

// TestDeletingASuspendedAccountKeepsTheSuspension covers a suspended user
// who deletes the account and signs up again with the same email: no code
// is sent until the suspension would have ended.
//
// Before, the new account was active at once.
func TestDeletingASuspendedAccountKeepsTheSuspension(t *testing.T) {
	e := apptest.New(t)
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	super.c.Do(http.MethodPost, "/users/"+userID(t, e, "tara@example.com")+"/sanction",
		map[string]any{"sanction": "suspend7Days", "reason": "Spam messages"}, apptest.Key()).Must(t, http.StatusNoContent)
	e.Advance(2 * time.Minute)
	tenant.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "confirm"}, apptest.Key()).Must(t, http.StatusNoContent)
	tenant.Do(http.MethodDelete, "/me", map[string]string{"code": e.Mail.Code("tara@example.com")}, "").Must(t, http.StatusNoContent)

	again := func() string {
		sent := len(e.Mail.Sent)
		e.Client("/v1").Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signUp", "role": "tenant",
			"email": "tara@example.com", "fullName": "Tara Sen", "ageConfirmed": true, "termsAccepted": true}, apptest.Key()).Must(t, http.StatusNoContent)
		if len(e.Mail.Sent) == sent {
			return ""
		}
		return e.Mail.Sent[len(e.Mail.Sent)-1].Subject
	}
	e.Advance(24 * time.Hour)
	if got := again(); got != "" {
		t.Fatalf("sign-up during the suspension was sent %q", got)
	}
	e.Advance(7 * 24 * time.Hour)
	if got := again(); got != "Your BricksMela sign-up code" {
		t.Fatalf("sign-up after the suspension ended was sent %q", got)
	}
}
