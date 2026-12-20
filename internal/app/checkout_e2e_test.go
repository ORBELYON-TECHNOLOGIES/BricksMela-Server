package app_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
)

// TestCheckoutRules pins every refusal of POST /orders (section 4) and what a
// valid order stores, so the checkout can be restructured safely.
func TestCheckoutRules(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	order := func(c *apptest.Client, body map[string]any) *apptest.Response {
		return c.Do(http.MethodPost, "/orders", body, apptest.Key())
	}
	for name, c := range map[string]struct {
		body map[string]any
		code string
	}{
		"unknown channel":         {map[string]any{"planCode": "tenant7", "channel": "upi"}, "VALIDATION_ERROR"},
		"bad PIN code":            {map[string]any{"planCode": "tenant7", "channel": "online", "gateways": appGateways, "billingPincode": "12"}, "VALIDATION_ERROR"},
		"bad GSTIN":               {map[string]any{"planCode": "tenant7", "channel": "online", "gateways": appGateways, "gstin": "NOTAGSTIN"}, "VALIDATION_ERROR"},
		"promo with auto-renew":   {map[string]any{"planCode": "tenant7", "channel": "online", "gateways": appGateways, "autoRenew": true, "promoCode": "WELCOME50"}, "PROMO_INVALID"},
		"Play product not set up": {map[string]any{"planCode": "tenant7", "channel": "googlePlay"}, "UNAVAILABLE"},
		// Cashfree needs the buyer's phone: verify a number first.
		"no verified number": {map[string]any{"planCode": "tenant7", "channel": "online", "gateways": appGateways}, "NUMBER_NOT_VERIFIED"},
		"unknown plan":       {map[string]any{"planCode": "gold", "channel": "online", "gateways": appGateways}, "VALIDATION_ERROR"},
		// Boost has no price until the Super Admin sets one.
		"unpriced boost": {map[string]any{"planCode": "boost7", "channel": "online", "gateways": appGateways}, "VALIDATION_ERROR"},
	} {
		if r := order(tenant, c.body); r.Code() != c.code {
			t.Errorf("%s: got %s, want %s (%s)", name, r.Code(), c.code, r.Raw)
		}
	}
	if n := e.Pay.Orders() + len(e.Cashfree.Orders); n != 0 {
		t.Fatalf("refused checkouts reached a gateway %d times", n)
	}
	ensureNumber(t, e, tenant)

	// Checkout allows 10 attempts a minute (section 29.1): the next group
	// starts a minute later.
	e.Advance(61 * time.Second)

	// A tenant buys a publisher plan only for roommate listings (section 3),
	// so not while those are switched off.
	e.Set(settings.FeatureRoommateListings, false)
	if r := order(tenant, map[string]any{"planCode": "publisher7", "channel": "online", "gateways": appGateways}); r.Code() != "FEATURE_OFF" {
		t.Fatalf("publisher plan with roommate listings off: %s", r.Raw)
	}
	e.Set(settings.FeatureRoommateListings, true)
	order(tenant, map[string]any{"planCode": "publisher7", "channel": "online", "gateways": appGateways}).Must(t, http.StatusOK)

	// A valid business purchase keeps the GSTIN (B2B invoice) and the PIN code.
	ok := order(tenant, map[string]any{"planCode": "tenant7", "channel": "online", "gateways": appGateways, "billingPincode": " 700091 ",
		"gstin": "19aabcu9603r1zm"}).Must(t, http.StatusOK)
	var gstin, pin string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT buyer_gstin, billing_pincode FROM billing.orders WHERE id = $1`,
		ok.Body["id"]).Scan(&gstin, &pin); err != nil {
		t.Fatal(err)
	}
	if gstin != "19AABCU9603R1ZM" || pin != "700091" {
		t.Fatalf("stored %q %q", gstin, pin)
	}

	e.Advance(61 * time.Second)

	// Boost: off until switched on; then publishers only, for their own Live
	// listing.
	if _, err := e.App.D.Pool.Exec(context.Background(), `INSERT INTO billing.prices (plan_code, version, price_paise, shown_paise, valid_from)
		VALUES ('boost7', 1, 9900, 9900, '2026-01-01T00:00:00Z');
		UPDATE billing.plans SET active = true WHERE code = 'boost7'`); err != nil {
		t.Fatal(err)
	}
	if r := order(tenant, map[string]any{"planCode": "boost7", "channel": "online", "gateways": appGateways}); r.Code() != "FEATURE_OFF" {
		t.Fatalf("boost while switched off: %s", r.Raw)
	}
	e.Set(settings.FeatureBoost, true)
	if r := order(tenant, map[string]any{"planCode": "boost7", "channel": "online", "gateways": appGateways}); r.Code() != "FORBIDDEN" {
		t.Fatalf("tenant boost: %s", r.Raw)
	}
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	// The general checkout never carries a listing: Boost has its own endpoint.
	if r := order(owner, map[string]any{"planCode": "boost7", "channel": "online", "gateways": appGateways, "listingId": "x"}); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("boost through the general checkout: %s", r.Raw)
	}
	boost := func(c *apptest.Client, listingID string) *apptest.Response {
		return c.Do(http.MethodPost, "/me/listings/"+listingID+"/boost", map[string]any{"planCode": "boost7", "channel": "online", "gateways": appGateways}, apptest.Key())
	}
	if r := boost(tenant, "01936b2f-0000-7000-8000-00000000dead"); r.Status != http.StatusForbidden {
		t.Fatalf("tenant boost endpoint: %s", r.Raw)
	}
	if r := boost(owner, "not-an-id"); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("boost with a bad listing ID: %s", r.Raw)
	}
	other := signUp(t, e, "owner", "rina@example.com", "Rina Das")
	theirs := submitListing(t, e, other, "Rina Das", "9830098300") // pending review, someone else's
	r := boost(owner, theirs)
	if r.Code() != "VALIDATION_ERROR" || !strings.Contains(string(r.Raw), "Only a live listing") {
		t.Fatalf("boosting another publisher's listing: %s", r.Raw)
	}
	r = boost(other, theirs)
	if r.Code() != "VALIDATION_ERROR" || !strings.Contains(string(r.Raw), "Only a live listing") {
		t.Fatalf("boosting a listing that is not live: %s", r.Raw)
	}
}
