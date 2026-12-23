package app_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
)

// TestSMSCodeReady covers AUTH-04 (SMS sign-in and a separate calling number)
// and NOTIF-04 (WhatsApp and SMS notifications) through the real MSG91 and
// WhatsApp clients against local stand-ins of those APIs.
func TestSMSCodeReady(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh") // owner's WhatsApp: 9830012345
	e.RunJobs("listing.coverSync")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	verifyWhatsApp(t, e, tenant, "9123456780")

	// Switched off (the launch default): hidden and "not available".
	guest := e.Client("/v1")
	if r := guest.Do(http.MethodPost, "/auth/phone/otp", map[string]string{"number": "9830012345"}, ""); r.Code() != "UNAVAILABLE" {
		t.Fatalf("SMS sign-in while off: %s", r.Raw)
	}
	if r := owner.Do(http.MethodPost, "/me/calling-number", map[string]string{"number": "9811122233"}, ""); r.Code() != "UNAVAILABLE" {
		t.Fatalf("calling number while off: %s", r.Raw)
	}
	if cfg := guest.Do(http.MethodGet, "/config", nil, "").Must(t, http.StatusOK); cfg.Body["features"].(map[string]any)["smsOtp"] != false {
		t.Fatalf("config must hide SMS: %s", cfg.Raw)
	}
	if n := len(e.Texts.Sent); n != 0 {
		t.Fatalf("%d messages sent while switched off", n)
	}

	e.Set(settings.FeatureSMSOtp, true)

	// Sign in with an SMS code to a verified number.
	guest.Do(http.MethodPost, "/auth/phone/otp", map[string]string{"number": "9830012345"}, "").Must(t, http.StatusNoContent)
	code := e.Texts.SMSCode("919830012345")
	if len(code) != 6 {
		t.Fatalf("no SMS code: %+v", e.Texts.Sent)
	}
	// An unknown number gets the same answer and no SMS (no account probing).
	before := len(e.Texts.Sent)
	guest.Do(http.MethodPost, "/auth/phone/otp", map[string]string{"number": "9700000001"}, "").Must(t, http.StatusNoContent)
	if len(e.Texts.Sent) != before {
		t.Fatal("an SMS went to a number with no account")
	}
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	if r := guest.Do(http.MethodPost, "/auth/phone/verify", map[string]string{"number": "9830012345", "code": wrong}, ""); r.Code() != "INVALID_CODE" {
		t.Fatalf("wrong SMS code: %s", r.Raw)
	}
	s := guest.Do(http.MethodPost, "/auth/phone/verify", map[string]string{"number": "9830012345", "code": code}, "").Must(t, http.StatusOK)
	phoneSession := e.Client("/v1")
	phoneSession.Access = s.Body["accessToken"].(string)
	if me := phoneSession.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK); me.Body["email"] != "owner@example.com" {
		t.Fatalf("SMS sign-in reached the wrong account: %s", me.Raw)
	}
	// A code works once.
	if r := guest.Do(http.MethodPost, "/auth/phone/verify", map[string]string{"number": "9830012345", "code": code}, ""); r.Code() != "INVALID_CODE" {
		t.Fatalf("reused SMS code: %s", r.Raw)
	}

	// A separate calling number, verified by SMS.
	if r := owner.Do(http.MethodPost, "/me/calling-number", map[string]string{"number": "12345"}, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("bad number: %s", r.Raw)
	}
	if r := owner.Do(http.MethodPost, "/me/calling-number", map[string]string{"number": "9811110000"}, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("a number MSG91 refuses must be a field error: %s", r.Raw)
	}
	owner.Do(http.MethodPost, "/me/calling-number", map[string]string{"number": "9811122233"}, "").Must(t, http.StatusNoContent)
	callCode := e.Texts.SMSCode("919811122233")
	if r := owner.Do(http.MethodPost, "/me/calling-number/confirm", map[string]string{"number": "9811122233", "code": wrong}, ""); r.Code() != "INVALID_CODE" {
		t.Fatalf("wrong calling-number code: %s", r.Raw)
	}
	me := owner.Do(http.MethodPost, "/me/calling-number/confirm", map[string]string{"number": "9811122233", "code": callCode}, "").Must(t, http.StatusOK)
	if me.Body["callingNumber"] != "9811122233" || me.Body["whatsappNumber"] != "9830012345" {
		t.Fatalf("calling number: %s", me.Raw)
	}
	// Either verified number now signs in.
	guest.Do(http.MethodPost, "/auth/phone/otp", map[string]string{"number": "9811122233"}, "").Must(t, http.StatusNoContent)
	if c := e.Texts.SMSCode("919811122233"); c == "" || c == callCode {
		t.Fatal("no sign-in code to the calling number")
	}

	// A paying tenant calls the calling number and WhatsApps the WhatsApp one.
	buy(t, e, tenant, "tenant7")
	num := tenant.Do(http.MethodPost, "/listings/"+id+"/reveal-number", nil, "").Must(t, http.StatusOK)
	if num.Body["phone"] != "+919811122233" || num.Body["whatsapp"] != "+919830012345" {
		t.Fatalf("reveal with calling number: %s", num.Raw)
	}

	// WhatsApp and SMS notifications: off until switched on, then sent with
	// the approved template of the type.
	e.Set(settings.FeatureSMSNotices, true)
	e.Set(settings.FeatureWhatsAppNotices, true)
	e.Set(settings.TextTemplate("sms", "leads"), "1207160000000000001")
	e.Set(settings.TextTemplate("whatsapp", "leads"), "new_lead")
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "shareWhatsApp": true,
		"message": "Can I visit on Sunday?", "consent": true}, apptest.Key()).Must(t, http.StatusOK)
	e.RunJobs("text")
	sms := e.Texts.Of("sms")
	last := sms[len(sms)-1]
	if last.To != "919811122233" || last.Template != "1207160000000000001" || !strings.Contains(last.Vars["VAR1"], "Tina P.") {
		t.Fatalf("lead SMS: %+v", last)
	}
	wa := e.Texts.Of("whatsapp")
	if len(wa) != 1 || wa[0].To != "919830012345" || wa[0].Template != "new_lead" || !strings.Contains(wa[0].Vars["1"], "Tina P.") {
		t.Fatalf("lead WhatsApp: %+v", wa)
	}
	for _, m := range append(sms, wa...) {
		if strings.Contains(m.Vars["VAR1"]+m.Vars["1"], "9123456780") {
			t.Fatal("a notification carried a phone number (AUTH-11)")
		}
	}
	// The lead: no calling number on the tenant, so calls go to WhatsApp's.
	leads := owner.Do(http.MethodGet, "/me/dashboard/leads", nil, "").Must(t, http.StatusOK)
	lead := leads.Body["items"].([]any)[0].(map[string]any)
	if lead["phone"] != "+919123456780" || lead["whatsapp"] != "+919123456780" {
		t.Fatalf("lead numbers: %v", lead)
	}

	// A type without a template is not sent; turning a type off stops it too.
	owner.Do(http.MethodPatch, "/me/notifications", map[string]any{"enabled": []string{"plan"}, "promotional": false}, "").
		Must(t, http.StatusOK)
	before = len(e.Texts.Sent)
	tenant.Do(http.MethodDelete, "/listings/"+id+"/tag", nil, "").Must(t, http.StatusNoContent)
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "shareWhatsApp": false,
		"message": "Again", "consent": true}, apptest.Key()).Must(t, http.StatusOK)
	e.RunJobs("text")
	if len(e.Texts.Sent) != before {
		t.Fatalf("a switched-off type was texted: %+v", e.Texts.Sent[before:])
	}

	// Removing the calling number returns calls to the WhatsApp number, even
	// with SMS switched off again.
	e.Set(settings.FeatureSMSOtp, false)
	if me := owner.Do(http.MethodDelete, "/me/calling-number", nil, "").Must(t, http.StatusOK); me.Body["callingNumber"] != nil {
		t.Fatalf("remove calling number: %s", me.Raw)
	}
	num = tenant.Do(http.MethodPost, "/listings/"+id+"/reveal-number", nil, "").Must(t, http.StatusOK)
	if num.Body["phone"] != "+919830012345" {
		t.Fatalf("reveal after removal: %s", num.Raw)
	}
}

// TestLeadSharesOnlyWhatTheTenantChose covers TAG-01 for a tenant with a
// separate calling number: a lead shared on WhatsApp only does not give the
// publisher the calling number, and a lead shared for calls only does not
// give the WhatsApp number.
func TestLeadSharesOnlyWhatTheTenantChose(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	e.Set(settings.FeatureSMSOtp, true)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")

	// Two tenants, each with a WhatsApp number and a separate calling number.
	tenantWith := func(email, name, whatsapp, calling string) *apptest.Client {
		c := signUp(t, e, "tenant", email, name)
		buy(t, e, c, "tenant7")
		verifyWhatsApp(t, e, c, whatsapp)
		c.Do(http.MethodPost, "/me/calling-number", map[string]string{"number": calling}, "").Must(t, http.StatusNoContent)
		c.Do(http.MethodPost, "/me/calling-number/confirm", map[string]string{"number": calling, "code": e.Texts.SMSCode("91" + calling)}, "").
			Must(t, http.StatusOK)
		return c
	}
	onWhatsApp := tenantWith("tina@example.com", "Tina Paul", "9123456780", "9811122233")
	onCalls := tenantWith("ravi@example.com", "Ravi Sen", "9123456781", "9811122244")
	onWhatsApp.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareWhatsApp": true, "consent": true}, apptest.Key()).Must(t, http.StatusOK)
	onCalls.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "consent": true}, apptest.Key()).Must(t, http.StatusOK)

	leads := owner.Do(http.MethodGet, "/me/dashboard/leads", nil, "").Must(t, http.StatusOK)
	shared := map[string]map[string]any{}
	for _, it := range leads.Body["items"].([]any) {
		m := it.(map[string]any)
		if m["shareWhatsApp"] == true {
			shared["WhatsApp only"] = m
		} else {
			shared["calls only"] = m
		}
	}
	if len(shared) != 2 {
		t.Fatalf("leads: %s", leads.Raw)
	}
	for how, want := range map[string][2]any{
		// "phone" is always filled: the apps show a lead without it as withdrawn.
		"WhatsApp only": {"+919123456780", "+919123456780"},
		"calls only":    {"+919811122244", nil},
	} {
		if got := shared[how]; got["phone"] != want[0] || got["whatsapp"] != want[1] {
			t.Fatalf("shared for %s: lead %v, want phone %v and whatsapp %v", how, got, want[0], want[1])
		}
	}
	for _, number := range []string{"9811122233", "9123456781"} {
		if strings.Contains(string(leads.Raw), number) {
			t.Fatalf("a number the tenant did not share (%s) reached the publisher: %s", number, leads.Raw)
		}
	}
}

// TestSMSSignInNeedsARecentProof covers a number that was verified long ago.
// By then the operator may have given it to someone else, so it no longer
// signs in until its holder verifies it again; and a number verified on a
// later account signs in to that one. A sign-in is itself a new proof.
//
// Before, a number verified once opened the oldest account that held it,
// for ever.
func TestSMSSignInNeedsARecentProof(t *testing.T) {
	e := apptest.New(t)
	e.Set(settings.FeatureSMSOtp, true)
	first := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	verifyWhatsApp(t, e, first, "9830012345")
	guest := e.Client("/v1")
	signInBySMS := func() string {
		t.Helper()
		guest.Do(http.MethodPost, "/auth/phone/otp", map[string]string{"number": "9830012345"}, "").Must(t, http.StatusNoContent)
		s := guest.Do(http.MethodPost, "/auth/phone/verify", map[string]string{"number": "9830012345", "code": e.Texts.SMSCode("919830012345")}, "").
			Must(t, http.StatusOK)
		c := e.Client("/v1")
		c.Access = s.Body["accessToken"].(string)
		return c.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK).Body["email"].(string)
	}
	// 80 days after the number was verified it signs in, and that sign-in
	// keeps it good for the 80 days after.
	for range 2 {
		e.Advance(80 * 24 * time.Hour)
		if who := signInBySMS(); who != "tina@example.com" {
			t.Fatalf("signed in as %s", who)
		}
	}
	e.Advance(100 * 24 * time.Hour)
	before := len(e.Texts.Sent)
	guest.Do(http.MethodPost, "/auth/phone/otp", map[string]string{"number": "9830012345"}, "").Must(t, http.StatusNoContent)
	if len(e.Texts.Sent) != before {
		t.Fatal("a sign-in code went to a number last proved 100 days ago")
	}
	// Its holder today verifies it on their own account: it signs in there.
	later := signUp(t, e, "tenant", "nita@example.com", "Nita Sen")
	verifyWhatsApp(t, e, later, "9830012345")
	if who := signInBySMS(); who != "nita@example.com" {
		t.Fatalf("the number signed in as %s, the account that verified it long ago", who)
	}
}
