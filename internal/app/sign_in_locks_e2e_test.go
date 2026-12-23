package app_test

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// TestParallelGuessesStayWithinTheLimit covers wrong passwords sent at the
// same moment. Ten in 15 minutes lock the account, however they arrive.
//
// Before, a guess was counted after its password had been checked, so
// guesses sent together were all checked before any of them counted.
func TestParallelGuessesStayWithinTheLimit(t *testing.T) {
	e := apptest.New(t)
	signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	const guesses = 24
	answers := make([]int, guesses)
	var wg sync.WaitGroup
	for i := range guesses {
		// Each from its own device and address, as a script would send them.
		c := e.Client("/v1")
		c.IP = fmt.Sprintf("203.0.113.%d", i+1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = c.Do(http.MethodPost, "/auth/password/login", map[string]string{"email": "tara@example.com", "password": "Wrong-Guess-" + c.IP}, "").Status
		}()
	}
	wg.Wait()
	checked, refused := 0, 0
	for _, status := range answers {
		switch status {
		case http.StatusUnauthorized:
			checked++
		case http.StatusTooManyRequests:
			refused++
		default:
			t.Fatalf("answers: %v", answers)
		}
	}
	if checked > 10 || refused != guesses-checked {
		t.Fatalf("passwords checked: %d of %d sent together (the limit is 10); refused: %d", checked, guesses, refused)
	}
}

// TestStaffLockIsPerAddress covers wrong passwords sent for a staff member's
// email by someone else. They lock the sender's address out of the account,
// not the staff member.
//
// Before, five wrong passwords from anywhere locked the account for 15
// minutes, so anyone who knew a Super Admin's email could keep them out.
func TestStaffLockIsPerAddress(t *testing.T) {
	e := apptest.New(t)
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	login := func(c *apptest.Client, password string) *apptest.Response {
		return c.Do(http.MethodPost, "/auth/login", map[string]string{"email": "owner@bricksmela.com", "password": password}, "")
	}
	from := func(ip string) *apptest.Client {
		c := e.Client("/admin/v1")
		c.IP = ip
		return c
	}
	stranger := from("203.0.113.50")
	for i := range 5 {
		if r := login(stranger, "Wrong-Guess-1"); r.Status != http.StatusUnauthorized {
			t.Fatalf("wrong password %d: %d %s", i+1, r.Status, r.Raw)
		}
	}
	if r := login(stranger, super.password); r.Status != http.StatusTooManyRequests {
		t.Fatalf("the sender's address after five wrong passwords: %d %s", r.Status, r.Raw)
	}
	// The staff member, from their own address, is not affected.
	login(from("198.51.100.7"), super.password).Must(t, http.StatusOK)

	// Guessing from many addresses is still stopped: 30 wrong passwords in
	// 15 minutes lock the account everywhere.
	for i := range 30 {
		c := from(fmt.Sprintf("203.0.113.%d", 100+i))
		if r := login(c, "Wrong-Guess-2"); r.Status != http.StatusUnauthorized {
			t.Fatalf("wrong password %d from a new address: %d %s", i+1, r.Status, r.Raw)
		}
	}
	if r := login(from("198.51.100.8"), super.password); r.Status != http.StatusTooManyRequests {
		t.Fatalf("after 30 wrong passwords from 30 addresses: %d %s", r.Status, r.Raw)
	}
}

// TestParallelSignInsKeepTheDeviceLimit covers one account signing in on
// several devices at the same moment: two sessions stay, as when they sign
// in one after another (BR-36).
//
// Before, sign-ins at the same moment each counted the same sessions, each
// found room, and all of them stayed signed in.
func TestParallelSignInsKeepTheDeviceLimit(t *testing.T) {
	e := apptest.New(t)
	c := e.Client("/v1")
	form := map[string]any{"purpose": "signUp", "role": "owner", "email": "ravi@example.com", "fullName": "Ravi Shankar",
		"ageConfirmed": true, "termsAccepted": true}
	c.Do(http.MethodPost, "/auth/email/otp", form, apptest.Key()).Must(t, http.StatusNoContent)
	delete(form, "purpose")
	form["code"], form["password"] = e.Mail.Code("ravi@example.com"), "Saffron-Harbour-48"
	c.Do(http.MethodPost, "/auth/password/signup", form, "").Must(t, http.StatusOK)

	const devices = 6
	var wg sync.WaitGroup
	for i := range devices {
		d := e.Client("/v1")
		d.IP = fmt.Sprintf("203.0.113.%d", i+1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.Do(http.MethodPost, "/auth/password/login", map[string]string{"email": "ravi@example.com", "password": "Saffron-Harbour-48"}, "")
		}()
	}
	wg.Wait()
	var live int
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM identity.sessions s JOIN identity.users u ON u.id = s.user_id
		WHERE u.email = 'ravi@example.com' AND s.revoked_at IS NULL`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 2 {
		t.Fatalf("sessions left signed in after %d sign-ins at once: %d, want 2", devices, live)
	}
}
