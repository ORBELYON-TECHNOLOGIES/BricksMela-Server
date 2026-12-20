package app_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/admin"
	"bricksmela/backend/internal/apptest"
)

// TestAdminContentAndJobs covers the settings list, moderation reason codes
// (ADMIN-06), staff sign-out, the end of a timed suspension (BR-35) and the
// cleanup of expired staff sign-in challenges.
func TestAdminContentAndJobs(t *testing.T) {
	e := apptest.New(t)
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	viewer := staff(t, e, "help@bricksmela.com", "Help Desk", false, map[string][]string{"users": {"view"}})

	// Settings: every definition with its kind and range.
	list := super.c.Do(http.MethodGet, "/settings", nil, "").Must(t, http.StatusOK)
	found := false
	for _, it := range list.Body["items"].([]any) {
		m := it.(map[string]any)
		if m["key"] == "listings.newPerDay" {
			found = m["kind"] != nil && m["min"] != nil && m["max"] != nil && m["value"] != nil
		}
	}
	if !found {
		t.Fatalf("settings list: %.400s", list.Raw)
	}
	if r := viewer.c.Do(http.MethodGet, "/settings", nil, ""); r.Status != http.StatusForbidden {
		t.Fatalf("settings without permission: %s", r.Raw)
	}

	// Reason codes: a label and a decision other than approve are required.
	save := func(c *apptest.Client, items []map[string]any) *apptest.Response {
		return c.Do(http.MethodPost, "/content/reason-codes", map[string]any{"items": items}, "")
	}
	for name, items := range map[string][]map[string]any{
		"approve":   {{"code": "ok", "label": "Fine", "decision": "approve", "active": true}},
		"no label":  {{"code": "blurry", "label": "  ", "decision": "requestChanges", "active": true}},
		"no code":   {{"code": "", "label": "Blurry", "decision": "requestChanges", "active": true}},
		"long code": {{"code": strings.Repeat("c", 41), "label": "Blurry", "decision": "requestChanges", "active": true}},
		"unknown":   {{"code": "odd", "label": "Odd", "decision": "shrug", "active": true}},
	} {
		if r := save(super.c, items); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("reason codes %s: %s", name, r.Raw)
		}
	}
	if r := save(viewer.c, []map[string]any{{"code": "blurry", "label": "Blurry photos", "decision": "requestChanges", "active": true}}); r.Status != http.StatusForbidden {
		t.Fatalf("reason codes without permission: %s", r.Raw)
	}
	save(super.c, []map[string]any{
		{"code": "fakeListing", "label": "Fake listing", "decision": "reject", "active": true},
		{"code": "blurry", "label": " Blurry photos\u0007 ", "decision": "requestChanges", "active": false},
	}).Must(t, http.StatusNoContent)
	codes := super.c.Do(http.MethodGet, "/content/reason-codes", nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(codes.Raw), `"label":"Blurry photos"`) || !strings.Contains(string(codes.Raw), `"code":"fakeListing"`) {
		t.Fatalf("reason codes: %s", codes.Raw)
	}
	if r := viewer.c.Do(http.MethodGet, "/content/reason-codes", nil, ""); r.Status != http.StatusForbidden {
		t.Fatalf("reason codes read without permission: %s", r.Raw)
	}

	// A 7-day suspension ends by itself.
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	tid := userID(t, e, "tina@example.com")
	written(t, super.c.Do(http.MethodPost, "/users/"+tid+"/sanction", map[string]any{"sanction": "suspend7Days", "reason": "Spam messages"}, ""))
	e.Periodic(admin.SanctionExpiryArgs{})
	if me := tenant.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK); me.Body["status"] != "suspended" {
		t.Fatalf("suspension ended early: %s", me.Raw)
	}

	// Staff sign-out ends that session only.
	super.c.Do(http.MethodPost, "/auth/logout", nil, "").Must(t, http.StatusNoContent)
	if r := super.c.Do(http.MethodGet, "/me", nil, ""); r.Status != http.StatusUnauthorized {
		t.Fatalf("staff session after sign-out: %s", r.Raw)
	}
	viewer.c.Do(http.MethodGet, "/users?q=tina", nil, "").Must(t, http.StatusOK)

	// It runs to the end of the 7th day after today (IST), like plans.
	e.Advance(7 * 24 * time.Hour)
	e.Periodic(admin.SanctionExpiryArgs{})
	if me := tenant.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK); me.Body["status"] != "suspended" {
		t.Fatalf("suspension ended before its last day was over: %s", me.Raw)
	}
	e.Advance(24 * time.Hour)
	e.Periodic(admin.SanctionExpiryArgs{})
	if me := tenant.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK); me.Body["status"] != "active" {
		t.Fatalf("suspension did not end: %s", me.Raw)
	}
	var ended int
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM admin.audit_log WHERE action = 'user.suspensionEnded'`).Scan(&ended); err != nil {
		t.Fatal(err)
	}
	if ended != 1 {
		t.Fatalf("suspension end audited %d times", ended)
	}

	// Expired sign-in challenges are removed.
	e.Periodic(admin.ChallengeCleanupArgs{})
	var left int
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM admin.challenges WHERE expires_at < $1`, e.Clock.Now()).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d expired challenges left", left)
	}
}
