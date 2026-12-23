package app_test

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// TestSupportTicketsAndDataExport covers SUP-01 (tickets, replies, limits,
// FAQ) and PRIV export (a ZIP of the user's data, emailed as a link).
func TestSupportTicketsAndDataExport(t *testing.T) {
	e := apptest.New(t)
	u := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")

	for name, body := range map[string]map[string]any{
		"unknown category": {"category": "gossip", "message": "hello"},
		"empty message":    {"category": "account", "message": "   "},
		"too long":         {"category": "account", "message": strings.Repeat("a", 2001)},
	} {
		if r := u.Do(http.MethodPost, "/support/tickets", body, apptest.Key()); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("%s: %s", name, r.Raw)
		}
	}
	key := apptest.Key()
	t1 := u.Do(http.MethodPost, "/support/tickets", map[string]any{"category": "payment", "message": "I was charged twice."}, key).
		Must(t, http.StatusOK)
	again := u.Do(http.MethodPost, "/support/tickets", map[string]any{"category": "payment", "message": "I was charged twice."}, key).
		Must(t, http.StatusOK)
	if t1.Body["id"] != again.Body["id"] {
		t.Fatal("a retried ticket must not be created twice")
	}
	id := t1.Body["id"].(string)
	u.Do(http.MethodPost, "/support/tickets/"+id+"/messages", map[string]any{"message": "Order 123."}, "").Must(t, http.StatusOK)
	if r := u.Do(http.MethodPost, "/support/tickets/not-a-ticket/messages", map[string]any{"message": "x"}, ""); r.Status != http.StatusNotFound {
		t.Fatalf("reply to an unknown ticket: %s", r.Raw)
	}
	// Another user cannot see or answer this ticket.
	other := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	if r := other.Do(http.MethodPost, "/support/tickets/"+id+"/messages", map[string]any{"message": "hi"}, ""); r.Status != http.StatusNotFound {
		t.Fatalf("another user's ticket: %s", r.Raw)
	}
	list := u.Do(http.MethodGet, "/support/tickets", nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(list.Raw), "Order 123.") {
		t.Fatalf("tickets: %s", list.Raw)
	}
	if r := other.Do(http.MethodGet, "/support/tickets", nil, "").Must(t, http.StatusOK); strings.Contains(string(r.Raw), id) {
		t.Fatal("tickets leaked across accounts")
	}
	// At most 10 tickets a day.
	for i := 0; i < 9; i++ {
		u.Do(http.MethodPost, "/support/tickets", map[string]any{"category": "other", "message": "note"}, apptest.Key()).Must(t, http.StatusOK)
	}
	if r := u.Do(http.MethodPost, "/support/tickets", map[string]any{"category": "other", "message": "note"}, apptest.Key()); r.Code() != "DAILY_LIMIT" {
		t.Fatalf("eleventh ticket: %s", r.Raw)
	}
	e.Client("/v1").Do(http.MethodGet, "/help/faq?q=refund", nil, "").Must(t, http.StatusOK)

	// Data export: a ZIP in private storage, a link by email.
	u.Do(http.MethodPost, "/me/data-export", nil, "").Must(t, http.StatusNoContent)
	e.RunJobs()
	var link string
	for _, m := range e.Mail.Sent {
		if m.To == "tina@example.com" && strings.Contains(m.Text, "https://") && strings.Contains(strings.ToLower(m.Subject), "data") {
			link = m.Text
		}
	}
	if link == "" {
		t.Fatalf("no export email: %+v", e.Mail.Sent)
	}
	var exportKey string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT object_key FROM privacy.data_exports WHERE user_id =
		(SELECT id FROM identity.users WHERE email = 'tina@example.com') ORDER BY requested_at DESC LIMIT 1`).Scan(&exportKey); err != nil {
		t.Fatalf("export record: %v", err)
	}
	data, err := e.Store.Get(context.Background(), "private", exportKey, 50<<20)
	if err != nil {
		t.Fatal(err)
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) == 0 {
		t.Fatalf("export is not a ZIP: %v", err)
	}
	if !bytes.Contains(data, []byte("charged twice")) && !zipHas(z, "charged twice") {
		t.Fatal("the export lacks the user's tickets")
	}
}

func zipHas(z *zip.Reader, want string) bool {
	for _, f := range z.File {
		r, err := f.Open()
		if err != nil {
			continue
		}
		var b bytes.Buffer
		_, _ = b.ReadFrom(r)
		r.Close()
		if strings.Contains(b.String(), want) {
			return true
		}
	}
	return false
}

// TestAccountChanges covers AUTH-07/08/12 and WEB-03: name and email
// changes with codes, accepting material terms, and deletion from the website.
func TestAccountChanges(t *testing.T) {
	e := apptest.New(t)
	u := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")

	// Name change needs a code sent to the account email.
	u.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "confirm"}, apptest.Key()).Must(t, http.StatusNoContent)
	code := e.Mail.Code("tina@example.com")
	// 2 to 80 characters with a letter (single names are allowed).
	for _, bad := range []string{"T", "12345", strings.Repeat("a", 81)} {
		if r := u.Do(http.MethodPatch, "/me", map[string]any{"fullName": bad, "code": code}, ""); r.Code() != "VALIDATION_ERROR" {
			t.Fatalf("name %q: %s", bad, r.Raw)
		}
	}
	if me := u.Do(http.MethodPatch, "/me", map[string]any{"fullName": "Tina  Paul Das", "code": code}, "").Must(t, http.StatusOK); me.Body["fullName"] != "Tina Paul Das" {
		t.Fatalf("name: %s", me.Raw)
	}

	// Email change needs codes to both addresses; an address in use is refused.
	signUp(t, e, "owner", "taken@example.com", "Sunil Ghosh")
	if r := u.Do(http.MethodPost, "/me/email/change", map[string]any{"email": "taken@example.com"}, ""); r.Status == http.StatusNoContent {
		t.Fatal("an email in use was accepted")
	}
	e.Advance(2 * time.Minute)
	u.Do(http.MethodPost, "/me/email/change", map[string]any{"email": "tina.new@example.com"}, "").Must(t, http.StatusNoContent)
	oldCode, newCode := e.Mail.Code("tina@example.com"), e.Mail.Code("tina.new@example.com")
	if r := u.Do(http.MethodPost, "/me/email/change/confirm", map[string]any{"email": "tina.new@example.com", "oldCode": newCode, "newCode": oldCode}, ""); r.Code() != "INVALID_CODE" {
		t.Fatalf("swapped codes: %s", r.Raw)
	}
	me := u.Do(http.MethodPost, "/me/email/change/confirm", map[string]any{"email": "tina.new@example.com", "oldCode": oldCode, "newCode": newCode}, "").
		Must(t, http.StatusOK)
	if me.Body["email"] != "tina.new@example.com" {
		t.Fatalf("email: %s", me.Raw)
	}

	// A material change to the terms must be accepted again.
	admin := staff(t, e, "legal@bricksmela.com", "Legal Desk", true, nil)
	admin.c.Do(http.MethodPost, "/content/legal", map[string]any{"type": "terms", "title": "Terms of use", "material": true,
		"sections": []map[string]string{{"heading": "1. Use", "body": "Renting only."}}, "totp": admin.totp(e)}, "").Must(t, http.StatusNoContent)
	me = u.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)
	v, ok := me.Body["pendingLegalVersion"].(float64)
	if !ok {
		t.Fatalf("material change not pending: %s", me.Raw)
	}
	if r := u.Do(http.MethodPost, "/me/legal/accept", map[string]any{"version": v + 1}, ""); r.Status == http.StatusOK {
		t.Fatal("accepting a version that does not exist")
	}
	if me := u.Do(http.MethodPost, "/me/legal/accept", map[string]any{"version": v}, "").Must(t, http.StatusOK); me.Body["pendingLegalVersion"] != nil {
		t.Fatalf("after accepting: %s", me.Raw)
	}

	// Deletion requested from the website (WEB-01): a code by email; unknown
	// emails get the same answer.
	web := e.Client("/v1")
	web.Do(http.MethodPost, "/account-deletion/request", map[string]any{"email": "nobody@example.com"}, "").Must(t, http.StatusNoContent)
	web.Do(http.MethodPost, "/account-deletion/request", map[string]any{"email": "tina.new@example.com"}, "").Must(t, http.StatusNoContent)
	dcode := e.Mail.Code("tina.new@example.com")
	if r := web.Do(http.MethodPost, "/account-deletion/confirm", map[string]any{"email": "tina.new@example.com", "code": "000000"}, ""); r.Code() != "INVALID_CODE" && dcode != "000000" {
		t.Fatalf("wrong deletion code: %s", r.Raw)
	}
	web.Do(http.MethodPost, "/account-deletion/confirm", map[string]any{"email": "tina.new@example.com", "code": dcode}, "").Must(t, http.StatusNoContent)
	if r := u.Do(http.MethodGet, "/me", nil, ""); r.Status != http.StatusUnauthorized {
		t.Fatalf("deleted account still signed in: %s", r.Raw)
	}
}
