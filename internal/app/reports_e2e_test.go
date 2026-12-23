package app_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// TestReportsQueueAndReviewModeration covers REPORT-01 and REVIEW-02: an item
// hidden by 3 reports reaches staff as Under review (it used to stay hidden
// with no one ever deciding); staff take action or dismiss; every reporter is
// told the outcome; moderators hide and restore reviews and replies, and the
// rating follows at once.
func TestReportsQueueAndReviewModeration(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	ctx := context.Background()
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9123456780")
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "consent": true}, apptest.Key()).Must(t, http.StatusOK)
	rid := tenant.Do(http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": 2, "text": "Not as shown."}, "").
		Must(t, http.StatusOK).Body["id"].(string)
	owner.Do(http.MethodPost, "/reviews/"+rid+"/reply", map[string]string{"text": "Please call us."}, "").Must(t, http.StatusOK)

	reporters := []*apptest.Client{
		signUp(t, e, "tenant", "r1@example.com", "Asha Roy"),
		signUp(t, e, "tenant", "r2@example.com", "Bina Das"),
		signUp(t, e, "tenant", "r3@example.com", "Chandan Pal"),
	}
	for i, c := range reporters {
		c.Do(http.MethodPost, "/reports", map[string]string{"target": "listing", "targetId": id, "reason": []string{"fake", "fake", "rented"}[i],
			"note": "Seen elsewhere"}, "").Must(t, http.StatusNoContent)
		c.Do(http.MethodPost, "/reports", map[string]string{"target": "review", "targetId": rid, "reason": "offensive"}, "").Must(t, http.StatusNoContent)
	}
	guest := e.Client("/v1")
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)

	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	queue := super.c.Do(http.MethodGet, "/reports", nil, "").Must(t, http.StatusOK)
	items := queue.Body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("reports queue: %s", queue.Raw)
	}
	byTarget := map[string]map[string]any{}
	for _, it := range items {
		m := it.(map[string]any)
		byTarget[m["target"].(string)] = m
		if m["status"] != "underReview" || m["reporters"].(float64) != 3 || m["listingName"] != "Lake View Residency" {
			t.Fatalf("queue item: %v", m)
		}
	}
	if r := byTarget["listing"]; r["itemStatus"] != "suspended" || r["reasons"].(map[string]any)["fake"].(float64) != 2 ||
		len(r["notes"].([]any)) != 3 {
		t.Fatalf("listing item: %v", r)
	}
	if r := byTarget["review"]; r["itemStatus"] != "hidden" || r["reviewText"] != "Not as shown." {
		t.Fatalf("review item: %v", r)
	}

	decide := func(c *apptest.Client, target, targetID string, body map[string]any) *apptest.Response {
		return c.Do(http.MethodPost, "/reports/"+target+"/"+targetID+"/decision", body, "")
	}
	viewer := staff(t, e, "view@bricksmela.com", "Viewer Only", false, map[string][]string{"moderation": {"view"}})
	if r := decide(viewer.c, "listing", id, map[string]any{"decision": "dismissed"}); r.Status != http.StatusForbidden {
		t.Fatalf("decision with view permission only: %s", r.Raw)
	}
	for name, r := range map[string]*apptest.Response{
		"unknown decision": decide(super.c, "listing", id, map[string]any{"decision": "maybe"}),
		"unknown target":   decide(super.c, "user", id, map[string]any{"decision": "dismissed"}),
	} {
		if r.Code() != "VALIDATION_ERROR" {
			t.Errorf("%s: %s", name, r.Raw)
		}
	}
	if r := decide(super.c, "listing", "not-an-id", map[string]any{"decision": "dismissed"}); r.Status != http.StatusNotFound {
		t.Fatalf("unknown item: %s", r.Raw)
	}

	// Dismissed: no breach, the listing is live again and the reporters are told.
	decide(super.c, "listing", id, map[string]any{"decision": "dismissed", "message": "Photos match the property."}).Must(t, http.StatusNoContent)
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	if r := decide(super.c, "listing", id, map[string]any{"decision": "dismissed"}); r.Status != http.StatusNotFound {
		t.Fatalf("deciding twice: %s", r.Raw)
	}
	told := func(contains string) int {
		t.Helper()
		var n int
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind = 'push' AND args->>'body' LIKE $1`,
			"%"+contains+"%").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := told("found that it follows our rules"); n != 3 {
		t.Fatalf("%d reporters told the listing outcome, want 3", n)
	}

	// Action taken on the review: it stays hidden, out of the rating.
	decide(super.c, "review", rid, map[string]any{"decision": "actionTaken"}).Must(t, http.StatusNoContent)
	if n := told("a review on Lake View Residency. We reviewed it and took action"); n != 3 {
		t.Fatalf("%d reporters told the review outcome, want 3", n)
	}
	rating := func() (float64, float64) {
		t.Helper()
		var avg, n float64
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT rating_avg, rating_count FROM listing.listings WHERE id = $1`, id).Scan(&avg, &n); err != nil {
			t.Fatal(err)
		}
		return avg, n
	}
	if _, n := rating(); n != 0 {
		t.Fatalf("a hidden review counts in the rating: %v", n)
	}
	var statuses []string
	rows, err := e.App.D.Pool.Query(ctx, `SELECT DISTINCT status FROM engagement.reports ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		statuses = append(statuses, s)
	}
	rows.Close()
	if strings.Join(statuses, ",") != "actionTaken,dismissed" {
		t.Fatalf("report statuses: %v", statuses)
	}
	if r := super.c.Do(http.MethodGet, "/reports", nil, "").Must(t, http.StatusOK); len(r.Body["items"].([]any)) != 0 {
		t.Fatalf("decided reports still queued: %s", r.Raw)
	}

	// Review moderation: hidden reviews are listed; staff restore one, then
	// hide only its reply; the rating follows at once.
	hidden := super.c.Do(http.MethodGet, "/reviews?status=hidden", nil, "").Must(t, http.StatusOK)
	if items := hidden.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["author"] != "Tina P." {
		t.Fatalf("hidden reviews: %s", hidden.Raw)
	}
	vis := func(body map[string]any) *apptest.Response {
		return super.c.Do(http.MethodPost, "/reviews/"+rid+"/visibility", body, "")
	}
	for name, body := range map[string]map[string]any{
		"nothing chosen": {"reason": "x"},
		"bad status":     {"review": "deleted"},
	} {
		if r := vis(body); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("%s: %s", name, r.Raw)
		}
	}
	if r := super.c.Do(http.MethodPost, "/reviews/not-an-id/visibility", map[string]any{"review": "visible"}, ""); r.Status != http.StatusNotFound {
		t.Fatalf("unknown review: %s", r.Raw)
	}
	vis(map[string]any{"review": "visible", "reason": "Appeal accepted"}).Must(t, http.StatusNoContent)
	if avg, n := rating(); n != 1 || avg != 2 {
		t.Fatalf("restored review not in the rating: %v %v", avg, n)
	}
	vis(map[string]any{"reply": "hidden", "reason": "Contact details"}).Must(t, http.StatusNoContent)
	details := tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(details.Raw), "Not as shown.") || strings.Contains(string(details.Raw), "Please call us.") {
		t.Fatalf("review shown without its hidden reply: %s", details.Raw)
	}
	if r := super.c.Do(http.MethodGet, "/reviews?status=nonsense", nil, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("bad status filter: %s", r.Raw)
	}
	if r := viewer.c.Do(http.MethodPost, "/reviews/"+rid+"/visibility", map[string]any{"review": "hidden"}, ""); r.Status != http.StatusForbidden {
		t.Fatalf("hiding with view permission only: %s", r.Raw)
	}

	// Action taken on a listing: rejected with a reason code, through moderation.
	reporters[0].Do(http.MethodPost, "/reports", map[string]string{"target": "listing", "targetId": id, "reason": "fake"}, "").
		Must(t, http.StatusNoContent)
	if r := decide(super.c, "listing", id, map[string]any{"decision": "actionTaken"}); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("rejecting without a reason code: %s", r.Raw)
	}
	decide(super.c, "listing", id, map[string]any{"decision": "actionTaken", "reasonCode": "saleOrRera", "message": "Sale listing."}).
		Must(t, http.StatusNoContent)
	if s := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK).Body["status"]; s != "rejected" {
		t.Fatalf("listing after action taken: %v", s)
	}
	audit := super.c.Do(http.MethodGet, "/audit?q=report", nil, "").Must(t, http.StatusOK)
	for _, a := range []string{"report.dismissed", "report.actionTaken"} {
		if !strings.Contains(string(audit.Raw), a) {
			t.Errorf("audit lacks %s", a)
		}
	}
}

// TestReportsOfItemsThatChanged covers two cases around reports. A reported
// review that its author then deletes leaves the staff list working (one such
// row used to fail the whole list). And a listing that was not Live when the
// reports hid it goes back to what it was when staff dismiss them, not to
// Live: here one paused by its publisher.
func TestReportsOfItemsThatChanged(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9123456780")
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "consent": true}, apptest.Key()).Must(t, http.StatusOK)
	review := tenant.Do(http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": 2, "text": "Not as shown."}, "").
		Must(t, http.StatusOK).Body["id"].(string)
	reporters := []*apptest.Client{
		signUp(t, e, "tenant", "r1@example.com", "Asha Roy"),
		signUp(t, e, "tenant", "r2@example.com", "Bina Das"),
		signUp(t, e, "tenant", "r3@example.com", "Chandan Pal"),
	}
	reporters[0].Do(http.MethodPost, "/reports", map[string]string{"target": "review", "targetId": review, "reason": "offensive"}, "").
		Must(t, http.StatusNoContent)
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	if n := len(super.c.Do(http.MethodGet, "/reports", nil, "").Must(t, http.StatusOK).Body["items"].([]any)); n != 1 {
		t.Fatalf("%d reported items, want the review", n)
	}
	tenant.Do(http.MethodDelete, "/listings/"+id+"/reviews", nil, "").Must(t, http.StatusNoContent)
	if n := len(super.c.Do(http.MethodGet, "/reports", nil, "").Must(t, http.StatusOK).Body["items"].([]any)); n != 0 {
		t.Fatalf("%d reported items after the review was deleted", n)
	}

	// The publisher pauses the listing; three reports then suspend it.
	owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "pause"}, "").Must(t, http.StatusOK)
	for _, c := range reporters {
		c.Do(http.MethodPost, "/reports", map[string]string{"target": "listing", "targetId": id, "reason": "fake"}, "").Must(t, http.StatusNoContent)
	}
	status := func() string {
		t.Helper()
		var s string
		if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT status FROM listing.listings WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := status(); s != "suspended" {
		t.Fatalf("after three reports: %s", s)
	}
	super.c.Do(http.MethodPost, "/reports/listing/"+id+"/decision", map[string]string{"decision": "dismissed"}, "").Must(t, http.StatusNoContent)
	if s := status(); s != "pausedByPublisher" {
		t.Fatalf("after the reports were dismissed: %s, want it paused as the publisher left it", s)
	}
	e.Client("/v1").Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)
}
