package app_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
)

// startKYC begins e-KYC and returns the Setu request ID from the consent URL.
func startKYC(t *testing.T, c *apptest.Client) string {
	t.Helper()
	k := c.Do(http.MethodPost, "/me/kyc", nil, "").Must(t, http.StatusOK)
	u, _ := k.Body["url"].(string)
	if k.Body["status"] != "pending" || !strings.HasPrefix(u, "https://digilocker.test/login/") {
		t.Fatalf("start: %s", k.Raw)
	}
	return strings.TrimPrefix(u, "https://digilocker.test/login/")
}

// browserReturn is DigiLocker sending the user's browser back (no token).
func browserReturn(t *testing.T, e *apptest.Env, query url.Values) string {
	t.Helper()
	res, err := http.Get(e.Server.URL + "/v1/kyc/return?" + query.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("return page: %d %s", res.StatusCode, b)
	}
	return string(b)
}

// TestEKYCCodeReady covers MOD-05: DigiLocker e-KYC through Setu, the
// minimal stored result, the 'Verified ID' badge and the e-KYC go-live mode.
func TestEKYCCodeReady(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")

	// Switched off: hidden and refused.
	if r := owner.Do(http.MethodPost, "/me/kyc", nil, ""); r.Code() != "UNAVAILABLE" {
		t.Fatalf("e-KYC while off: %s", r.Raw)
	}
	e.Set(settings.FeatureEKYC, true)
	if r := tenant.Do(http.MethodPost, "/me/kyc", nil, ""); r.Code() != "FORBIDDEN" {
		t.Fatalf("tenants do not verify ID: %s", r.Raw)
	}

	// A forged return for an unknown request changes nothing.
	if page := browserReturn(t, e, url.Values{"success": {"True"}, "id": {"forged"}}); !strings.Contains(page, "could not verify") {
		t.Fatalf("forged return: %s", page)
	}
	id := startKYC(t, owner)
	// "success=True" before the user consented: the server asks Setu and
	// finds nothing, so the request stays pending.
	browserReturn(t, e, url.Values{"success": {"True"}, "id": {id}})
	if k := owner.Do(http.MethodGet, "/me/kyc", nil, "").Must(t, http.StatusOK); k.Body["status"] != "pending" {
		t.Fatalf("unconsented return must not verify: %s", k.Raw)
	}
	// Consent with the account's name (case and spaces ignored).
	e.Setu.Consent(id, "SUNIL  GHOSH")
	if page := browserReturn(t, e, url.Values{"success": {"True"}, "id": {id}, "scope": {"ADHAR"}}); !strings.Contains(page, "Your ID is verified") {
		t.Fatalf("return page: %s", page)
	}
	k := owner.Do(http.MethodGet, "/me/kyc", nil, "").Must(t, http.StatusOK)
	if k.Body["status"] != "verified" || k.Body["aadhaarLast4"] != "1234" || k.Body["verifiedAt"] == nil {
		t.Fatalf("kyc status: %s", k.Raw)
	}
	if me := owner.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK); me.Body["idVerified"] != true {
		t.Fatalf("me: %s", me.Raw)
	}
	if len(e.Setu.Revoked) != 1 || e.Setu.Revoked[0] != id {
		t.Fatalf("DigiLocker access must be revoked at once: %v", e.Setu.Revoked)
	}
	// Only the minimal result is stored: no name, date of birth, address or photo.
	var row string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT row_to_json(k)::text FROM identity.kyc k`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"SUNIL", "1990", "700091", "BASE64PHOTO", "xxxx"} {
		if strings.Contains(row, leaked) {
			t.Fatalf("stored more than the minimal result (%q): %s", leaked, row)
		}
	}
	if r := owner.Do(http.MethodPost, "/me/kyc", nil, ""); r.Code() != "CONFLICT" {
		t.Fatalf("verifying twice: %s", r.Raw)
	}

	// e-KYC go-live mode: the verified publisher's listing goes live by itself...
	e.Set(settings.GoLiveMode, "ekyc")
	verifiedListing := publishListing(t, e, owner, "Sunil Ghosh")
	e.RunJobs("listing.coverSync")
	// ...and subscribers see the 'Verified ID' badge.
	verifyWhatsApp(t, e, tenant, "9123456780")
	buy(t, e, tenant, "tenant7")
	det := tenant.Do(http.MethodGet, "/listings/"+verifiedListing, nil, "").Must(t, http.StatusOK)
	if pub := det.Body["listing"].(map[string]any)["publisher"].(map[string]any); pub["idVerified"] != true {
		t.Fatalf("badge: %v", pub)
	}

	// A name change takes the badge away until the ID is checked again: the
	// check vouched for the old name. Before, the badge stayed under any
	// new name.
	owner.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "confirm"}, apptest.Key()).Must(t, http.StatusNoContent)
	owner.Do(http.MethodPatch, "/me", map[string]any{"fullName": "Somebody Else", "code": e.Mail.Code("owner@example.com")}, "").Must(t, http.StatusOK)
	if k := owner.Do(http.MethodGet, "/me/kyc", nil, "").Must(t, http.StatusOK); k.Body["status"] != "failed" || k.Body["verifiedAt"] != nil {
		t.Fatalf("e-KYC after a name change: %s", k.Raw)
	}
	if me := owner.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK); me.Body["idVerified"] == true {
		t.Fatalf("the badge survived a name change: %s", me.Raw)
	}
	if det := tenant.Do(http.MethodGet, "/listings/"+verifiedListing, nil, "").Must(t, http.StatusOK); det.Body["listing"].(map[string]any)["publisher"].(map[string]any)["idVerified"] == true {
		t.Fatalf("the listing still shows the badge: %s", det.Raw)
	}
	again := startKYC(t, owner)
	e.Setu.Consent(again, "Somebody Else")
	if k := owner.Do(http.MethodPost, "/me/kyc/check", nil, "").Must(t, http.StatusOK); k.Body["status"] != "verified" {
		t.Fatalf("verifying again under the new name: %s", k.Raw)
	}

	// A publisher whose Aadhaar name differs is not verified, and in the
	// e-KYC mode their listing waits for a moderator.
	second := signUp(t, e, "owner", "rina@example.com", "Rina Das")
	mismatchRequest := startKYC(t, second)
	e.Setu.Consent(mismatchRequest, "Somebody Else")
	// The app's check finishes it even if the browser never came back.
	if k := second.Do(http.MethodPost, "/me/kyc/check", nil, "").Must(t, http.StatusOK); k.Body["status"] != "nameMismatch" {
		t.Fatalf("name mismatch: %s", k.Raw)
	}
	waitingListing := submitListing(t, e, second, "Rina Das", "9830098300")
	var autoAt *string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT auto_live_at::text FROM moderation.queue WHERE listing_id = $1`, waitingListing).
		Scan(&autoAt); err != nil {
		t.Fatal(err)
	}
	if autoAt != nil {
		t.Fatal("an unverified publisher's listing must wait for a moderator in the e-KYC mode")
	}

	// A declined consent fails the request.
	other := signUp(t, e, "owner", "other@example.com", "Amit Roy")
	declinedRequest := startKYC(t, other)
	browserReturn(t, e, url.Values{"success": {"False"}, "id": {declinedRequest}, "errCode": {"user_denied"}})
	if k := other.Do(http.MethodGet, "/me/kyc", nil, "").Must(t, http.StatusOK); k.Body["status"] != "failed" {
		t.Fatalf("declined: %s", k.Raw)
	}
}
