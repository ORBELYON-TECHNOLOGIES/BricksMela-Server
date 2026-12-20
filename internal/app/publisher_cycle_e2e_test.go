package app_test

import (
	"net/http"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/billing"
	"bricksmela/backend/internal/providers/payments"
)

// TestPublisherSuspensionAndPlanRenewal covers section 3.5, BR-15 and BR-16:
// an account suspension hides every listing and reinstating restores each to
// exactly where it was; a one-time plan's end deletes its listings; an
// auto-renew plan's end pauses them (even after auto-renew was turned off)
// and renewing in time brings them back.
func TestPublisherSuspensionAndPlanRenewal(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	// publisher7 is also sold on Google Play (used below for auto-renew).
	super.c.Do(http.MethodPost, "/prices/publisher7/providers", map[string]any{"playProductId": "publisher_7_days", "totp": super.totp(e)}, "").
		Must(t, http.StatusNoContent)
	super.c.Do(http.MethodPost, "/prices/publisher7/play-synced", map[string]any{"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	owner := signUp(t, e, "owner", "sunil@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	uid := userID(t, e, "sunil@example.com")
	guest := e.Client("/v1")
	status := func() string {
		t.Helper()
		return owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK).Body["status"].(string)
	}
	sanction := func(s string) {
		t.Helper()
		written(t, super.c.Do(http.MethodPost, "/users/"+uid+"/sanction", map[string]any{"sanction": s, "reason": "Review " + s}, ""))
	}

	// Live: hidden while suspended, live again after.
	sanction("suspendUntilResolved")
	if s := status(); s != "suspended" {
		t.Fatalf("listing of a suspended account: %s", s)
	}
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	if r := owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "pause"}, ""); r.Status == http.StatusOK {
		t.Fatalf("a suspended account changed a listing: %s", r.Raw)
	}
	sanction("reinstate")
	if s := status(); s != "live" {
		t.Fatalf("after reinstating: %s", s)
	}
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)

	// Paused by the publisher: back to paused, not live.
	owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "pause"}, "").Must(t, http.StatusOK)
	sanction("suspend7Days")
	if s := status(); s != "suspended" {
		t.Fatalf("paused listing of a suspended account: %s", s)
	}
	sanction("reinstate")
	if s := status(); s != "pausedByPublisher" {
		t.Fatalf("a paused listing came back as %s", s)
	}
	owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "resume"}, "").Must(t, http.StatusOK)

	// A one-time plan ends: its listings are deleted (BR-16).
	planEnd := func(c *apptest.Client) time.Time {
		t.Helper()
		ent := c.Do(http.MethodGet, "/me/subscriptions?audience=publisher", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
		ends, err := time.Parse(time.RFC3339Nano, ent["endsAt"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return ends
	}
	e.Advance(planEnd(owner).Sub(e.Clock.Now()) + time.Hour)
	e.Periodic(billing.ExpireArgs{})
	owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)

	// BR-15: the last purchase was auto-renew (Google Play), then auto-renew
	// was turned off. At the end the listing is paused, not deleted, and
	// renewing in time restores it.
	play, srv := newFakePlay(t)
	e.App.D.Play = &payments.Play{PackageName: "com.bricksmela.app", BaseURL: srv.URL, Client: srv.Client(),
		Tokens: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "play-token"})}
	broker := signUp(t, e, "owner", "ravi@example.com", "Ravi Sen") // a second owner
	lid := publishListingWith(t, e, broker, "Ravi Sen", "9830054321")
	o := broker.Do(http.MethodPost, "/orders", map[string]any{"planCode": "publisher7", "channel": "googlePlay", "autoRenew": true}, apptest.Key()).
		Must(t, http.StatusOK)
	oid := o.Body["id"].(string)
	play.mu.Lock()
	play.subs["sub-1"] = map[string]any{"latestOrderId": "GPA.7", "subscriptionState": "SUBSCRIPTION_STATE_ACTIVE",
		"acknowledgementState": "ACKNOWLEDGEMENT_STATE_PENDING", "externalAccountIdentifiers": map[string]any{"obfuscatedExternalAccountId": oid},
		"lineItems": []map[string]any{{"productId": "publisher_7_days", "expiryTime": e.Clock.Now().Add(14 * 24 * time.Hour).Format(time.RFC3339),
			"autoRenewingPlan": map[string]any{"autoRenewEnabled": true}}}}
	play.mu.Unlock()
	if r := broker.Do(http.MethodPost, "/orders/"+oid+"/confirm", map[string]any{"playPurchaseToken": "sub-1"}, "confirm-"+oid).Must(t, http.StatusOK); r.Body["state"] != "success" {
		t.Fatalf("Play subscription: %s", r.Raw)
	}
	off := broker.Do(http.MethodPatch, "/me/subscriptions", map[string]any{"audience": "publisher", "autoRenew": false}, "").Must(t, http.StatusOK)
	if off.Body["entitlement"].(map[string]any)["autoRenew"] != false {
		t.Fatalf("auto-renew off: %s", off.Raw)
	}
	brokerStatus := func() string {
		t.Helper()
		return broker.Do(http.MethodGet, "/me/listings/"+lid, nil, "").Must(t, http.StatusOK).Body["status"].(string)
	}
	e.Advance(planEnd(broker).Sub(e.Clock.Now()) + time.Hour)
	e.Periodic(billing.ExpireArgs{})
	if s := brokerStatus(); s != "pausedPlanExpired" {
		t.Fatalf("auto-renew plan turned off, at its end: %s (want paused, not deleted)", s)
	}
	guest.Do(http.MethodGet, "/listings/"+lid, nil, "").Must(t, http.StatusNotFound)
	if r := broker.Do(http.MethodPatch, "/me/listings/"+lid, map[string]any{"action": "resume"}, ""); r.Status == http.StatusOK {
		t.Fatalf("resumed without a plan: %s", r.Raw)
	}
	buy(t, e, broker, "publisher7")
	e.RunJobs()
	if s := brokerStatus(); s != "live" {
		t.Fatalf("listing after renewing: %s", s)
	}
	guest.Do(http.MethodGet, "/listings/"+lid, nil, "").Must(t, http.StatusOK)
}
