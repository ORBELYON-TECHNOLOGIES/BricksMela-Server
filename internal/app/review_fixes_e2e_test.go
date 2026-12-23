package app_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/platform/settings"
)

// listingStatus reads a listing's status from the database.
func listingStatus(t *testing.T, e *apptest.Env, id string) string {
	t.Helper()
	var status string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT status FROM listing.listings WHERE id = $1`, id).Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// TestResumedListingStaysInSearch covers a listing that left search after
// its availability reminder had gone out and is brought back later. Going
// live again starts the availability check afresh.
//
// Before, the old reminder was kept: the hourly check found it weeks old and
// paused the listing again about an hour after the publisher resumed it,
// with no new reminder. The same happened after a renewed plan or a restore
// by staff.
func TestResumedListingStaysInSearch(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	buy(t, e, owner, "publisher30") // a plan that lasts through the test
	e.Advance(7*24*time.Hour + time.Hour)
	e.Periodic(listing.AvailabilityArgs{}) // the reminder goes out
	owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "pause"}, "").Must(t, http.StatusOK)
	e.Advance(20 * 24 * time.Hour)
	owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "resume"}, "").Must(t, http.StatusOK)
	e.Advance(time.Hour)
	e.Periodic(listing.AvailabilityArgs{})
	if s := listingStatus(t, e, id); s != "live" {
		t.Fatalf("an hour after it was resumed the listing is %s, want live", s)
	}
	// The check runs on from the day it was resumed.
	e.Advance(7 * 24 * time.Hour)
	e.Periodic(listing.AvailabilityArgs{})
	e.Advance(3*24*time.Hour + time.Hour)
	e.Periodic(listing.AvailabilityArgs{})
	if s := listingStatus(t, e, id); s != "liveNotConfirmed" {
		t.Fatalf("ten days after it was resumed, unconfirmed: %s, want liveNotConfirmed", s)
	}
}

// TestOwnListingCannotBeTagged covers a tenant who also has a listing (a
// roommate wanted) and Tags it: refused, and so is the review a Tag allows.
func TestOwnListingCannotBeTagged(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	// The same person holds a tenant plan too, so only the ownership check
	// can refuse.
	if _, err := e.App.D.Pool.Exec(context.Background(), `UPDATE identity.users SET role = 'tenant' WHERE email = 'owner@example.com'`); err != nil {
		t.Fatal(err)
	}
	own := signIn(t, e, "owner@example.com")
	buy(t, e, own, "tenant7")
	if r := own.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "consent": true}, apptest.Key()); r.Status != http.StatusForbidden {
		t.Fatalf("Tag on one's own listing: %d %s", r.Status, r.Raw)
	}
	if r := own.Do(http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": 5, "text": "Wonderful place."}, ""); r.Status != http.StatusForbidden {
		t.Fatalf("review of one's own listing: %d %s", r.Status, r.Raw)
	}
	// Anyone else can.
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9123456780")
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "consent": true}, apptest.Key()).Must(t, http.StatusOK)
}

// TestDocumentRequestHoldsTheListing covers a moderator who asks for
// documents during review while listings go live by themselves after a wait.
// The listing waits for the moderator: an edit by the publisher does not
// start the wait again.
//
// Before, any edit set a new go-live time, and the listing went live an hour
// later without anyone having seen a document.
func TestDocumentRequestHoldsTheListing(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	content := listingContent(e.Clock.Now().Add(48 * time.Hour))
	id := submitListingContent(t, e, owner, "Sunil Ghosh", "9830012345", content)
	if s := listingStatus(t, e, id); s != "pendingReview" {
		t.Fatalf("submitted listing: %s", s)
	}
	super.c.Do(http.MethodPost, "/moderation/queue/"+id+"/decision", map[string]any{"decision": "askDocuments", "reasonCode": "documentsNeeded",
		"message": "Please send the electricity bill."}, apptest.Key()).Must(t, http.StatusNoContent)
	// The publisher saves the listing again, unchanged.
	owner.Do(http.MethodPatch, "/me/listings/"+id, content, "").Must(t, http.StatusOK)
	e.Advance(time.Duration(e.App.D.S().Int(settings.AutoLiveMinutes)+5) * time.Minute)
	e.RunJobs()
	if s := listingStatus(t, e, id); s != "pendingReview" {
		t.Fatalf("a listing waiting for documents went %s by itself", s)
	}
	// The moderator's approval ends the hold.
	super.c.Do(http.MethodPost, "/moderation/queue/"+id+"/decision", map[string]any{"decision": "approve"}, apptest.Key()).Must(t, http.StatusNoContent)
	if s := listingStatus(t, e, id); s != "live" {
		t.Fatalf("after the approval: %s", s)
	}
}

// TestReportsDismissedWhileTheAccountIsSuspended covers a listing hidden by
// reports whose publisher's account is then suspended. Dismissing the
// reports does not put the listing back in search during the suspension; it
// returns when the account is reinstated.
func TestReportsDismissedWhileTheAccountIsSuspended(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	for _, email := range []string{"r1@example.com", "r2@example.com", "r3@example.com"} {
		signUp(t, e, "tenant", email, "Asha Roy").Do(http.MethodPost, "/reports",
			map[string]string{"target": "listing", "targetId": id, "reason": "fake"}, "").Must(t, http.StatusNoContent)
	}
	if s := listingStatus(t, e, id); s != "suspended" {
		t.Fatalf("after three reports: %s", s)
	}
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	uid := userID(t, e, "owner@example.com")
	super.c.Do(http.MethodPost, "/users/"+uid+"/sanction", map[string]any{"sanction": "suspend7Days", "reason": "Repeated complaints"}, "").
		Must(t, http.StatusNoContent)
	super.c.Do(http.MethodPost, "/reports/listing/"+id+"/decision", map[string]string{"decision": "dismissed"}, "").Must(t, http.StatusNoContent)
	if s := listingStatus(t, e, id); s != "suspended" {
		t.Fatalf("reports dismissed during the account suspension: the listing is %s", s)
	}
	e.Client("/v1").Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)

	// The account is reinstated: the listing is back.
	super.c.Do(http.MethodPost, "/users/"+uid+"/sanction", map[string]any{"sanction": "reinstate", "reason": "Appeal accepted"}, "").
		Must(t, http.StatusNoContent)
	if s := listingStatus(t, e, id); s != "live" {
		t.Fatalf("after the account was reinstated: %s", s)
	}
	e.Client("/v1").Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
}

// TestBanThroughModerationNeedsTheCode covers the ban a moderator makes from
// a listing's case. It is as final as the ban on the Users screen, so it
// needs the same fresh authenticator code.
//
// Before, this path took no code: a session left open on a shared computer
// was enough to ban a publisher for good.
func TestBanThroughModerationNeedsTheCode(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := submitListing(t, e, owner, "Sunil Ghosh", "9830012345")
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	ownerStatus := func() string {
		var status string
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT status FROM identity.users WHERE email = 'owner@example.com'`).Scan(&status); err != nil {
			t.Fatal(err)
		}
		return status
	}
	decide := func(code string) *apptest.Response {
		body := map[string]any{"decision": "banPublisher", "reasonCode": "saleOrRera", "message": "Repeated sale listings."}
		if code != "" {
			body["totp"] = code
		}
		return super.c.Do(http.MethodPost, "/moderation/queue/"+id+"/decision", body, apptest.Key())
	}
	if r := decide(""); r.Status == http.StatusNoContent || ownerStatus() == "banned" {
		t.Fatalf("a ban without a code: %d %s, account %s", r.Status, r.Raw, ownerStatus())
	}
	if r := decide("000000"); r.Code() != "INVALID_CODE" || ownerStatus() == "banned" {
		t.Fatalf("a ban with a wrong code: %s, account %s", r.Raw, ownerStatus())
	}
	decide(super.totp(e)).Must(t, http.StatusNoContent)
	if got := ownerStatus(); got != "banned" {
		t.Fatalf("account after the ban: %s", got)
	}
}
