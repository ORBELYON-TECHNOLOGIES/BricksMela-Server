package app_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/notify"
)

// TestHiddenReviewDoesNotReturnByDeleteAndRepost covers a review that staff
// hid, deleted by its author and written again. The new review waits for
// staff, as an edited one does.
//
// Before, deleting the hidden review and posting again showed the new
// review at once.
func TestHiddenReviewDoesNotReturnByDeleteAndRepost(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	ctx := context.Background()
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9123456780")
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "consent": true}, apptest.Key()).Must(t, http.StatusOK)
	rid := tenant.Do(http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": 1, "text": "Not as shown."}, "").
		Must(t, http.StatusOK).Body["id"].(string)
	e.RunJobs()
	announced := func() int {
		n := 0
		for _, p := range e.Push.Sent {
			if p.Title == "New review" {
				n++
			}
		}
		return n
	}
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	hidden := "hidden"
	if r := super.c.Do(http.MethodPost, "/reviews/"+rid+"/visibility", map[string]any{"review": hidden, "reason": "Abusive"}, ""); r.Status >= 300 {
		t.Fatalf("hiding the review: %d %s", r.Status, r.Raw)
	}

	tenant.Do(http.MethodDelete, "/listings/"+id+"/reviews", nil, "").Must(t, http.StatusNoContent)
	var kept int
	var text string
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT count(*), coalesce(max(text), '') FROM engagement.reviews
		WHERE listing_id = $1 AND withdrawn_at IS NOT NULL`, id).Scan(&kept, &text); err != nil || kept != 1 || text != "" {
		t.Fatalf("the deleted review: %d kept, text %q (%v)", kept, text, err)
	}
	// For its author it is gone: deleting again finds nothing.
	tenant.Do(http.MethodDelete, "/listings/"+id+"/reviews", nil, "").Must(t, http.StatusNotFound)
	if list := super.c.Do(http.MethodGet, "/reviews?status=hidden", nil, "").Must(t, http.StatusOK).Body["items"].([]any); len(list) != 0 {
		t.Fatalf("staff still see the deleted review: %v", list)
	}

	before := announced()
	tenant.Do(http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": 1, "text": "Still not as shown."}, "").Must(t, http.StatusOK)
	e.RunJobs()
	var status string
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT status FROM engagement.reviews WHERE listing_id = $1 AND withdrawn_at IS NULL`, id).Scan(&status); err != nil || status != "flagged" {
		t.Fatalf("the review written again: %q (%v), want flagged", status, err)
	}
	if n := announced(); n != before {
		t.Fatalf("the publisher was told of a review that waits for staff (%d announcements, %d before)", n, before)
	}
}

// TestReportsOnAClosedListing covers reports on a listing that reports have
// suspended: its bed counts cannot be changed meanwhile, and when the
// publisher deletes it the reports can still be closed as acted on.
//
// Before, the bed count of a suspended listing could be changed, and
// closing the reports of a deleted listing as acted on was refused.
func TestReportsOnAClosedListing(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	for _, email := range []string{"r1@example.com", "r2@example.com", "r3@example.com"} {
		c := signUp(t, e, "tenant", email, "Asha Roy")
		c.Do(http.MethodPost, "/reports", map[string]string{"target": "listing", "targetId": id, "reason": "fake"}, "").Must(t, http.StatusNoContent)
	}
	if got := listingStatus(t, e, id); got != "suspended" {
		t.Fatalf("after three reports: %s", got)
	}
	if r := owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"roomOptionId": "opt-1", "availableBeds": 2}, ""); r.Code() != "CONFLICT" {
		t.Fatalf("bed count of a suspended listing: %d %s", r.Status, r.Raw)
	}
	owner.Do(http.MethodDelete, "/me/listings/"+id, nil, "").Must(t, http.StatusNoContent)

	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	super.c.Do(http.MethodPost, "/reports/listing/"+id+"/decision", map[string]any{"decision": "actionTaken", "reasonCode": "saleOrRera",
		"message": "Removed by its publisher."}, "").Must(t, http.StatusNoContent)
	var open int
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM engagement.reports
		WHERE target_id = $1 AND status IN ('open', 'underReview')`, id).Scan(&open); err != nil || open != 0 {
		t.Fatalf("reports still open: %d (%v)", open, err)
	}
	if got := listingStatus(t, e, id); got != "deleted" {
		t.Fatalf("status after the reports were closed: %s", got)
	}
}

// TestPushRetryReachesOnlyTheMissedDevice covers a push to a user with two
// devices when the push service fails for one of them: the next attempt
// sends to that device alone.
//
// Before, every attempt sent to both, so the device that was reached got
// the same notification up to five times.
func TestPushRetryReachesOnlyTheMissedDevice(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	first := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	second := signIn(t, e, "tara@example.com")
	first.Do(http.MethodPost, "/me/devices", map[string]string{"pushToken": "token-reached", "platform": "android"}, "").Must(t, http.StatusNoContent)
	second.Do(http.MethodPost, "/me/devices", map[string]string{"pushToken": "token-missed", "platform": "android"}, "").Must(t, http.StatusNoContent)

	w := &notify.PushWorker{D: e.App.D}
	attempt := func(n int) error {
		return w.Work(ctx, &river.Job[notify.PushArgs]{JobRow: &rivertype.JobRow{ID: 4242, Attempt: n},
			Args: notify.PushArgs{UserID: userID(t, e, "tara@example.com"), Title: "Plan renewed", Body: "Your plan was renewed."}})
	}
	sentTo := func(token string) int {
		n := 0
		for _, p := range e.Push.Sent {
			if p.Token == token && p.Title == "Plan renewed" {
				n++
			}
		}
		return n
	}
	e.Push.FailToken = "token-missed"
	if err := attempt(1); err == nil {
		t.Fatal("the attempt with an unreachable device did not ask to be tried again")
	}
	e.Push.FailToken = ""
	if err := attempt(2); err != nil {
		t.Fatal(err)
	}
	if a, b := sentTo("token-reached"), sentTo("token-missed"); a != 1 || b != 1 {
		t.Fatalf("copies delivered: %d to the device reached the first time, %d to the one missed; want 1 and 1", a, b)
	}
}
