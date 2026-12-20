package app_test

import (
	"net/http"
	"strings"
	"testing"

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
