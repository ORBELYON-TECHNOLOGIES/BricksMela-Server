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

// TestHiddenListingsThroughAPlanEnd covers listings that were not Live when
// an auto-renew plan ended (BR-15, section 5.9). One suspended by reports is
// kept, not deleted: when staff dismiss the reports it waits for the plan
// like the publisher's other listings, and renewing brings it back. One the
// publisher had paused comes back paused after renewing, not Live.
func TestHiddenListingsThroughAPlanEnd(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	guest := e.Client("/v1")
	reporters := []*apptest.Client{
		signUp(t, e, "tenant", "r1@example.com", "Asha Roy"),
		signUp(t, e, "tenant", "r2@example.com", "Bina Das"),
		signUp(t, e, "tenant", "r3@example.com", "Chandan Pal"),
	}
	owner := signUp(t, e, "owner", "sunil@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	// autoRenewPlan buys an auto-renew plan and turns auto-renew off, so
	// nothing renews it during the test: at its end listings are paused.
	autoRenewPlan := func() {
		t.Helper()
		o := order(t, owner, "publisher7", true, []string{"cashfree"}).Must(t, http.StatusOK)
		e.Cashfree.Authorize(checkout(t, o)["subscriptionRef"].(string))
		if s := confirmOrder(t, owner, o.Body["id"].(string)); s != "success" {
			t.Fatalf("auto-renew plan: %s", s)
		}
		owner.Do(http.MethodPatch, "/me/subscriptions", map[string]any{"audience": "publisher", "autoRenew": false}, "").Must(t, http.StatusOK)
	}
	status := func() string {
		t.Helper()
		return owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK).Body["status"].(string)
	}
	endPlan := func() {
		t.Helper()
		ent := owner.Do(http.MethodGet, "/me/subscriptions?audience=publisher", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
		ends, err := time.Parse(time.RFC3339Nano, ent["endsAt"].(string))
		if err != nil {
			t.Fatal(err)
		}
		e.Advance(ends.Sub(e.Clock.Now()) + time.Hour)
		e.Periodic(billing.ExpireArgs{})
	}

	// Suspended by reports when the plan ends.
	autoRenewPlan()
	for _, c := range reporters {
		c.Do(http.MethodPost, "/reports", map[string]string{"target": "listing", "targetId": id, "reason": "fake"}, "").Must(t, http.StatusNoContent)
	}
	if s := status(); s != "suspended" {
		t.Fatalf("after three reports: %s", s)
	}
	endPlan()
	if s := status(); s != "suspended" {
		t.Fatalf("a suspended listing at the end of an auto-renew plan: %s (want it kept, still suspended)", s)
	}
	// Staff sign in now: a session from before the plan's days would have ended.
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	super.c.Do(http.MethodPost, "/reports/listing/"+id+"/decision", map[string]any{"decision": "dismissed"}, "").Must(t, http.StatusNoContent)
	if s := status(); s != "pausedPlanExpired" {
		t.Fatalf("reports dismissed with no plan: %s (want it waiting for the plan)", s)
	}
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	buy(t, e, owner, "publisher7")
	e.RunJobs()
	if s := status(); s != "live" {
		t.Fatalf("after renewing: %s", s)
	}
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)

	// Paused by its publisher when the plan ends.
	autoRenewPlan()
	owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "pause"}, "").Must(t, http.StatusOK)
	endPlan()
	if s := status(); s != "pausedPlanExpired" {
		t.Fatalf("a paused listing at the end of an auto-renew plan: %s", s)
	}
	buy(t, e, owner, "publisher7")
	e.RunJobs()
	if s := status(); s != "pausedByPublisher" {
		t.Fatalf("after renewing: %s (want it paused as the publisher left it)", s)
	}
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "resume"}, "").Must(t, http.StatusOK)
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
}
