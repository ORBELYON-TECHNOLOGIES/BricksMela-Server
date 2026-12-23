package app_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/admin"
	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/secure"
)

type staffLogin struct {
	c        *apptest.Client
	secret   string
	password string
}

// staff creates a staff account and signs it in with password and TOTP.
func staff(t *testing.T, e *apptest.Env, email, name string, super bool, perms map[string][]string) *staffLogin {
	t.Helper()
	var password, secret string
	err := db.Tx(context.Background(), e.App.D.Pool, func(tx pgx.Tx) error {
		var err error
		password, secret, _, err = admin.CreateStaff(context.Background(), e.App.D, tx, email, name, super, perms)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	c := e.Client("/admin/v1")
	ch := c.Do(http.MethodPost, "/auth/login", map[string]string{"email": email, "password": password}, "").Must(t, http.StatusOK)
	res := c.Do(http.MethodPost, "/auth/totp", map[string]string{"challenge": ch.Body["challenge"].(string),
		"code": secure.TOTP(secret, e.Clock.Now())}, "").Must(t, http.StatusOK)
	c.Access, c.Refresh = res.Body["accessToken"].(string), res.Body["refreshToken"].(string)
	s := &staffLogin{c: c, secret: secret, password: password}
	// A temporary password must be changed before anything else.
	if res.Body["staff"].(map[string]any)["mustChangePassword"] != true {
		t.Fatal("new staff account not marked for a password change")
	}
	c.Do(http.MethodGet, "/dashboard", nil, "").Must(t, http.StatusForbidden)
	s.password = "Saffron-Harbour-" + password[:6]
	c.Do(http.MethodPost, "/me/password", map[string]string{"currentPassword": password, "newPassword": s.password,
		"totp": s.totp(e)}, "").Must(t, http.StatusNoContent)
	return s
}

// totp is a fresh code: each code is accepted once, so the clock moves on.
func (s *staffLogin) totp(e *apptest.Env) string {
	e.Advance(31 * time.Second)
	return secure.TOTP(s.secret, e.Clock.Now())
}

func TestStaffSignInPermissionsAndAudit(t *testing.T) {
	e := apptest.New(t)
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	me := super.c.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)
	if me.Body["isSuperAdmin"] != true {
		t.Fatalf("me: %s", me.Raw)
	}
	staff(t, e, "emergency@bricksmela.com", "Emergency Account", true, nil)
	// A third Super Admin cannot be created (section 3.4).
	err := db.Tx(context.Background(), e.App.D.Pool, func(tx pgx.Tx) error {
		_, _, _, err := admin.CreateStaff(context.Background(), e.App.D, tx, "third@bricksmela.com", "Third One", true, nil)
		return err
	})
	if err == nil {
		t.Fatal("a third Super Admin was created")
	}

	// Wrong TOTP: refused; the challenge allows 5 attempts.
	c := e.Client("/admin/v1")
	ch := c.Do(http.MethodPost, "/auth/login", map[string]string{"email": "owner@bricksmela.com", "password": super.password}, "").Must(t, http.StatusOK)
	if r := c.Do(http.MethodPost, "/auth/totp", map[string]string{"challenge": ch.Body["challenge"].(string), "code": "000000"}, ""); r.Code() != "INVALID_CODE" {
		t.Fatalf("wrong totp: %s", r.Raw)
	}

	// A moderator sees the queue but cannot change prices or settings.
	mod := staff(t, e, "mod@bricksmela.com", "Mita Bose", false, map[string][]string{"moderation": {"view", "approve"}, "dashboard": {"view"}})
	mod.c.Do(http.MethodGet, "/moderation/queue", nil, "").Must(t, http.StatusOK)
	mod.c.Do(http.MethodGet, "/dashboard", nil, "").Must(t, http.StatusOK)
	mod.c.Do(http.MethodGet, "/prices", nil, "").Must(t, http.StatusForbidden)
	if r := mod.c.Do(http.MethodPatch, "/settings/fairUse.tagsPerDay", map[string]any{"value": 5, "totp": mod.totp(e)}, ""); r.Status != http.StatusForbidden {
		t.Fatalf("moderator changed a setting: %s", r.Raw)
	}

	// The Super Admin changes a setting with a fresh TOTP; without it, refused.
	if r := super.c.Do(http.MethodPatch, "/settings/fairUse.tagsPerDay", map[string]any{"value": 25}, ""); r.Code() != "INVALID_CODE" {
		t.Fatalf("setting without totp: %s", r.Raw)
	}
	// Nothing the client sends stands for "no code needed": "-" was once
	// read that way and let a sensitive change through without a code.
	for _, code := range []string{"-", " ", "000000"} {
		if r := super.c.Do(http.MethodPatch, "/settings/fairUse.tagsPerDay", map[string]any{"value": 25, "totp": code}, ""); r.Code() != "INVALID_CODE" {
			t.Fatalf("setting with the code %q: %s", code, r.Raw)
		}
	}
	if cfg := e.Client("/v1").Do(http.MethodGet, "/config", nil, "").Must(t, http.StatusOK); cfg.Body["fairUse"].(map[string]any)["tags"].(float64) == 25 {
		t.Fatalf("a setting was changed without a code: %s", cfg.Raw)
	}
	if r := super.c.Do(http.MethodPatch, "/settings/fairUse.tagsPerDay", map[string]any{"value": 99999, "totp": super.totp(e)}, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("out-of-range setting: %s", r.Raw)
	}
	super.c.Do(http.MethodPatch, "/settings/fairUse.tagsPerDay", map[string]any{"value": 25, "totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	cfg := e.Client("/v1").Do(http.MethodGet, "/config", nil, "").Must(t, http.StatusOK)
	if cfg.Body["fairUse"].(map[string]any)["tags"].(float64) != 25 {
		t.Fatalf("setting not applied: %s", cfg.Raw)
	}
	// A TOTP code works once.
	code := super.totp(e)
	super.c.Do(http.MethodPatch, "/settings/fairUse.tagsPerDay", map[string]any{"value": 20, "totp": code}, "").Must(t, http.StatusNoContent)
	if r := super.c.Do(http.MethodPatch, "/settings/fairUse.tagsPerDay", map[string]any{"value": 21, "totp": code}, ""); r.Code() != "INVALID_CODE" {
		t.Fatalf("replayed totp: %s", r.Raw)
	}

	// Price change: a new version; the old orders keep theirs.
	super.c.Do(http.MethodPost, "/prices/tenant7", map[string]any{"pricePaise": 7500, "shownPaise": 30000, "totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	plans := e.Client("/v1").Do(http.MethodGet, "/plans?audience=tenant", nil, "").Must(t, http.StatusOK)
	for _, p := range plans.Body["items"].([]any) {
		p := p.(map[string]any)
		if p["code"] == "tenant7" && (p["pricePaise"].(float64) != 7500 || p["priceVersion"].(float64) != 2) {
			t.Fatalf("price: %v", p)
		}
	}

	// Every action is in the audit log, which cannot be edited.
	audit := super.c.Do(http.MethodGet, "/audit?q=setting", nil, "").Must(t, http.StatusOK)
	if len(audit.Body["items"].([]any)) < 2 {
		t.Fatalf("audit: %s", audit.Raw)
	}
	if _, err := e.App.D.Pool.Exec(context.Background(), `UPDATE admin.audit_log SET reason = 'x'`); err == nil {
		t.Fatal("audit log was edited")
	}

	// Disabling a staff account ends its session at once.
	super.c.Do(http.MethodPost, "/staff", map[string]any{"id": staffID(t, e, "mod@bricksmela.com"), "name": "Mita Bose",
		"email": "mod@bricksmela.com", "disabled": true, "permissions": map[string][]string{}, "totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	mod.c.Do(http.MethodGet, "/moderation/queue", nil, "").Must(t, http.StatusUnauthorized)
}

func staffID(t *testing.T, e *apptest.Env, email string) string {
	var id string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT id::text FROM admin.staff WHERE email = $1`, email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestModerationRejectRefundAndBan(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	// Manual approval: listings wait for a moderator.
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	super.c.Do(http.MethodPatch, "/settings/moderation.goLiveMode", map[string]any{"value": "manual", "totp": super.totp(e)}, "").Must(t, http.StatusNoContent)

	owner := signUp(t, e, "broker", "broker@example.com", "Bikash Roy")
	content := listingContent(e.Clock.Now().Add(24 * time.Hour))
	content["rent"].(map[string]any)["brokeragePaise"] = 900000
	id := owner.Do(http.MethodPost, "/me/listings", content, "").Must(t, http.StatusOK).Body["id"].(string)
	verifyWhatsApp(t, e, owner, "9831111111")
	buy(t, e, owner, "publisher7")
	// Without a photo the listing cannot be submitted.
	decl := owner.Do(http.MethodGet, "/me/declaration", nil, "").Must(t, http.StatusOK)
	r := owner.Do(http.MethodPost, "/me/listings/"+id+"/declaration", map[string]any{"declarationVersion": decl.Body["version"],
		"typedName": "Bikash Roy", "signaturePng": apptest.PNG(), "agreed": true}, apptest.Key())
	if r.Code() != "VALIDATION_ERROR" || !strings.Contains(string(r.Raw), "photoMissing") {
		t.Fatalf("submit without photo: %s", r.Raw)
	}

	// With a photo it goes to the queue and waits (manual mode).
	id = publishManual(t, e, owner, "Bikash Roy")
	queue := super.c.Do(http.MethodGet, "/moderation/queue", nil, "").Must(t, http.StatusOK)
	if len(queue.Body["items"].([]any)) != 1 {
		t.Fatalf("queue: %s", queue.Raw)
	}
	cse := super.c.Do(http.MethodGet, "/moderation/queue/"+id, nil, "").Must(t, http.StatusOK)
	if cse.Body["declaration"].(map[string]any)["sha256"] == nil {
		t.Fatalf("declaration record missing: %s", cse.Raw)
	}
	super.c.Do(http.MethodPost, "/moderation/queue/"+id+"/declaration-pdf", nil, "").Must(t, http.StatusOK)

	// Rejecting needs a reason; every listing under the plan rejected and
	// none live makes the plan refundable (BR-17).
	if r := super.c.Do(http.MethodPost, "/moderation/queue/"+id+"/decision", map[string]any{"decision": "reject"}, apptest.Key()); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("reject without reason: %s", r.Raw)
	}
	super.c.Do(http.MethodPost, "/moderation/queue/"+id+"/decision", map[string]any{"decision": "reject", "reasonCode": "saleOrRera",
		"message": "This is a resale."}, apptest.Key()).Must(t, http.StatusNoContent)
	got := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK)
	if got.Body["status"] != "rejected" || !strings.Contains(got.Body["statusNote"].(string), "Sale or RERA") {
		t.Fatalf("rejected: %s", got.Raw)
	}
	// Rejected is final: it can only be deleted.
	if r := owner.Do(http.MethodPatch, "/me/listings/"+id, content, ""); r.Status != http.StatusConflict {
		t.Fatalf("edit after reject: %s", r.Raw)
	}
	refunds := super.c.Do(http.MethodGet, "/refunds", nil, "").Must(t, http.StatusOK)
	items := refunds.Body["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["status"] != "due" || items[0].(map[string]any)["amountPaise"].(float64) != 5900 {
		t.Fatalf("refund: %s", refunds.Raw)
	}
	super.c.Do(http.MethodPost, "/refunds/"+items[0].(map[string]any)["id"].(string)+"/approve", map[string]any{"totp": super.totp(e)}, "").
		Must(t, http.StatusNoContent)
	inv := owner.Do(http.MethodGet, "/me/invoices", nil, "").Must(t, http.StatusOK)
	var credit, tax int
	for _, i := range inv.Body["items"].([]any) {
		i := i.(map[string]any)
		if i["isCreditNote"] == true {
			credit++
		} else {
			tax++
			if !strings.HasPrefix(i["number"].(string), "BM/2026-27/") {
				t.Errorf("invoice number %v", i["number"])
			}
			if i["cgstPaise"].(float64)+i["sgstPaise"].(float64)+i["igstPaise"].(float64) != 900 {
				t.Errorf("GST split: %v", i)
			}
		}
	}
	if credit != 1 || tax != 1 {
		t.Fatalf("invoices: %s", inv.Raw)
	}
	ent := owner.Do(http.MethodGet, "/me/subscriptions?audience=publisher", nil, "").Must(t, http.StatusOK)
	if ent.Body["entitlement"].(map[string]any)["status"] != "ended" {
		t.Fatalf("refunded plan still active: %s", ent.Raw)
	}

	// Ban: the account is closed and the email can never sign up again.
	super.c.Do(http.MethodPost, "/users/"+userID(t, e, "broker@example.com")+"/sanction", map[string]any{"sanction": "ban",
		"reason": "Repeated fraud", "totp": super.totp(e)}, apptest.Key()).Must(t, http.StatusNoContent)
	owner.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusUnauthorized)
	// The request is answered like any other; no code and no email go out.
	sent := len(e.Mail.Sent)
	e.Client("/v1").Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signUp", "role": "owner",
		"email": "broker@example.com", "fullName": "Bikash Roy", "ageConfirmed": true, "termsAccepted": true}, apptest.Key()).Must(t, http.StatusNoContent)
	if len(e.Mail.Sent) != sent {
		t.Fatalf("a banned email asked to sign up again and was sent: %s", e.Mail.Sent[len(e.Mail.Sent)-1].Subject)
	}
}

func userID(t *testing.T, e *apptest.Env, email string) string {
	var id string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT id::text FROM identity.users WHERE email = $1`, email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// publishManual submits a complete listing that stays Pending Review.
func publishManual(t *testing.T, e *apptest.Env, owner *apptest.Client, name string) string {
	t.Helper()
	content := listingContent(e.Clock.Now().Add(24 * time.Hour))
	content["rent"].(map[string]any)["brokeragePaise"] = 900000
	content["address"].(map[string]any)["fullAddress"] = "44 Sector Five Road"
	id := owner.Do(http.MethodPost, "/me/listings", content, "").Must(t, http.StatusOK).Body["id"].(string)
	webp := mustRead(t, "../apptest/testdata/photo.webp")
	up := owner.Do(http.MethodPost, "/me/listings/"+id+"/photos/upload-urls",
		map[string]any{"photos": []map[string]any{{"bytes": len(webp), "contentType": "image/webp", "label": "mainRoom"}}}, "").Must(t, http.StatusOK)
	slot := up.Body["uploads"].([]any)[0].(map[string]any)
	e.Store.Upload(slot["uploadUrl"].(string), webp)
	e.Advance(10 * time.Second)
	e.RunJobs("photo.process")
	content["photos"] = []map[string]any{{"id": slot["photoId"], "label": "mainRoom", "isCover": true}}
	owner.Do(http.MethodPatch, "/me/listings/"+id, content, "").Must(t, http.StatusOK)
	decl := owner.Do(http.MethodGet, "/me/declaration", nil, "").Must(t, http.StatusOK)
	owner.Do(http.MethodPost, "/me/listings/"+id+"/declaration", map[string]any{"declarationVersion": decl.Body["version"],
		"typedName": name, "signaturePng": apptest.PNG(), "agreed": true}, apptest.Key()).Must(t, http.StatusOK)
	e.Advance(2 * time.Hour)
	e.RunJobs()
	if s := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK).Body["status"]; s != "pendingReview" {
		t.Fatalf("manual mode went live: %v", s)
	}
	return id
}

func TestPlanProvidersAndContentScreens(t *testing.T) {
	e := apptest.New(t)
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	super.c.Do(http.MethodPost, "/prices/tenant30/providers", map[string]any{"playProductId": "tenant_30_days",
		"razorpayPlanId": "plan_ABC123", "totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	if r := super.c.Do(http.MethodPost, "/prices/tenant30/providers", map[string]any{"playProductId": "bad id!", "totp": super.totp(e)}, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("bad product id: %s", r.Raw)
	}
	prices := super.c.Do(http.MethodGet, "/prices", nil, "").Must(t, http.StatusOK)
	var found bool
	for _, p := range prices.Body["items"].([]any) {
		p := p.(map[string]any)
		if p["code"] == "tenant30" {
			found = p["playProductId"] == "tenant_30_days" && p["razorpayPlanId"] == "plan_ABC123" && p["playSynced"] == false
		}
		if p["code"] == "boost7" && (p["active"] != false || p["pricePaise"].(float64) != 0) {
			t.Fatalf("boost plan: %v", p)
		}
	}
	if !found {
		t.Fatalf("providers not saved: %s", prices.Raw)
	}
	super.c.Do(http.MethodPost, "/prices/tenant30/play-synced", map[string]any{"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)

	// Legal documents: published versions, a material change asks users again.
	super.c.Do(http.MethodPost, "/content/legal", map[string]any{"type": "terms", "title": "Terms of use", "material": true,
		"sections": []map[string]string{{"heading": "1. About", "body": "BricksMela is a rent-only marketplace."}}, "totp": super.totp(e)}, "").
		Must(t, http.StatusNoContent)
	legal := super.c.Do(http.MethodGet, "/content/legal", nil, "").Must(t, http.StatusOK)
	if len(legal.Body["items"].([]any)) != 1 {
		t.Fatalf("legal: %s", legal.Raw)
	}
	pub := e.Client("/v1").Do(http.MethodGet, "/legal/terms", nil, "").Must(t, http.StatusOK)
	if pub.Body["version"].(float64) != 1 {
		t.Fatalf("public terms: %s", pub.Raw)
	}
	u := signUp(t, e, "tenant", "lina@example.com", "Lina Roy")
	if me := u.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK); me.Body["pendingLegalVersion"] != nil {
		t.Fatalf("a new user accepted the current terms at sign-up: %s", me.Raw)
	}

	// Word lists and reason codes read back as saved.
	super.c.Do(http.MethodPost, "/content/word-lists/abusive", map[string]any{"phrases": []string{"idiot", " idiot ", "fool"}}, "").
		Must(t, http.StatusNoContent)
	words := super.c.Do(http.MethodGet, "/content/word-lists/abusive", nil, "").Must(t, http.StatusOK)
	if len(words.Body["phrases"].([]any)) != 2 {
		t.Fatalf("word list: %s", words.Raw)
	}
	codes := super.c.Do(http.MethodGet, "/content/reason-codes", nil, "").Must(t, http.StatusOK)
	if len(codes.Body["items"].([]any)) < 10 {
		t.Fatalf("reason codes: %s", codes.Raw)
	}

	// Localities: saved, searchable, and suggested within seconds.
	loc := super.c.Do(http.MethodPost, "/content/localities", map[string]any{"name": "New Town", "city": "Kolkata", "state": "West Bengal",
		"pincodes": []string{"700156"}, "lat": 22.5958, "lng": 88.4795, "aliases": []map[string]string{{"alias": "Rajarhat", "kind": "short"}}}, "").
		Must(t, http.StatusOK)
	list := super.c.Do(http.MethodGet, "/content/localities?q=new", nil, "").Must(t, http.StatusOK)
	items := list.Body["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != loc.Body["id"] {
		t.Fatalf("localities: %s", list.Raw)
	}
	if err := e.App.Locations.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	sug := e.Client("/v1").Do(http.MethodGet, "/locations/suggest?q=rajarhat", nil, "").Must(t, http.StatusOK)
	if len(sug.Body["items"].([]any)) == 0 {
		t.Fatalf("alias not suggested: %s", sug.Raw)
	}
}

// TestConfirmationCodeCannotBeGuessed covers the authenticator code that
// confirms a sensitive staff change. Someone holding a stolen session does
// not have it and can only guess: after ten wrong codes no code is accepted,
// the session is ended, and the attempt is in the audit log.
//
// Before, wrong codes were not counted at all: a signed-in session could try
// every six-digit code.
func TestConfirmationCodeCannotBeGuessed(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	change := func(code string) *apptest.Response {
		return super.c.Do(http.MethodPatch, "/settings/fairUse.tagsPerDay", map[string]any{"value": 25, "totp": code}, "")
	}
	// A few slips followed by the right code are forgiven.
	for range 9 {
		if r := change("000000"); r.Code() != "INVALID_CODE" {
			t.Fatalf("a wrong code: %s", r.Raw)
		}
	}
	change(super.totp(e)).Must(t, http.StatusNoContent)
	for range 9 {
		if r := change("000000"); r.Code() != "INVALID_CODE" {
			t.Fatalf("a wrong code after a right one: %s", r.Raw)
		}
	}
	super.c.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)

	// The tenth wrong code in a row ends the session.
	if r := change("000000"); r.Code() != "INVALID_CODE" {
		t.Fatalf("the tenth wrong code: %s", r.Raw)
	}
	super.c.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusUnauthorized)
	var audited int
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM admin.audit_log WHERE action = 'staff.confirmationLocked'`).Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("audit entries for the ended session: %d (%v)", audited, err)
	}
	// Signing in again waits for the lock too, even with the right code.
	c := e.Client("/admin/v1")
	ch := c.Do(http.MethodPost, "/auth/login", map[string]string{"email": "owner@bricksmela.com", "password": super.password}, "").Must(t, http.StatusOK)
	if r := c.Do(http.MethodPost, "/auth/totp", map[string]string{"challenge": ch.Body["challenge"].(string), "code": super.totp(e)}, ""); r.Status != http.StatusTooManyRequests {
		t.Fatalf("sign-in during the lock: %d %s", r.Status, r.Raw)
	}
}
