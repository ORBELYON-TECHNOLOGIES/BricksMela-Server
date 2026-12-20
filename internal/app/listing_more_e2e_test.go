package app_test

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/listing"
)

// TestPublisherActions covers section 5.9: confirm availability, pause,
// resume, mark rented and relist, with the refusals for a wrong state, an
// unknown action, beds on a listing without room options, and deletion.
func TestPublisherActions(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	guest := e.Client("/v1")

	act := func(action any) *apptest.Response {
		return owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": action}, "")
	}
	expect := func(r *apptest.Response, status string) {
		t.Helper()
		if r.Must(t, http.StatusOK).Body["status"] != status {
			t.Fatalf("want %s: %s", status, r.Raw)
		}
	}
	for _, bad := range []any{"explode", 5} {
		if r := act(bad); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("action %v: %s", bad, r.Raw)
		}
	}
	for _, wrong := range []string{"resume", "relist"} {
		if r := act(wrong); r.Code() != "CONFLICT" {
			t.Errorf("%s on a live listing: %s", wrong, r.Raw)
		}
	}

	// Confirming a live listing records the date and keeps it live.
	before := e.Clock.Now()
	e.Advance(time.Hour)
	expect(owner.Do(http.MethodPost, "/me/listings/"+id+"/confirm-available", nil, ""), "live")
	var confirmed time.Time
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT last_confirmed_at FROM listing.listings WHERE id = $1`, id).Scan(&confirmed); err != nil ||
		!confirmed.After(before) {
		t.Fatalf("confirmation not recorded: %v %v", confirmed, err)
	}

	expect(act("pause"), "pausedByPublisher")
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	if r := owner.Do(http.MethodPost, "/me/listings/"+id+"/confirm-available", nil, ""); r.Code() != "CONFLICT" {
		t.Fatalf("confirming a paused listing: %s", r.Raw)
	}
	expect(act("resume"), "live")
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	expect(act("markRented"), "rented")
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	expect(act("relist"), "live")

	// Beds apply to PG / hostel room options only.
	if r := owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"roomOptionId": "opt-1", "availableBeds": -1}, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("negative beds: %s", r.Raw)
	}
	if r := owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"roomOptionId": "opt-1", "availableBeds": 2}, ""); r.Status != http.StatusNotFound {
		t.Fatalf("beds on a flat: %s", r.Raw)
	}

	// The publisher's list shows the listing; another user's list does not
	// (tenants may post roommate listings, so theirs is empty, not refused).
	mine := owner.Do(http.MethodGet, "/me/listings", nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(mine.Raw), id) {
		t.Fatalf("my listings: %s", mine.Raw)
	}
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	if r := tenant.Do(http.MethodGet, "/me/listings", nil, "").Must(t, http.StatusOK); strings.Contains(string(r.Raw), id) {
		t.Fatalf("another user's listings: %s", r.Raw)
	}

	// Deleted: gone for the publisher and the public; no more actions.
	owner.Do(http.MethodDelete, "/me/listings/"+id, nil, "").Must(t, http.StatusNoContent)
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	if r := act("pause"); r.Status == http.StatusOK {
		t.Fatalf("action on a deleted listing: %s", r.Raw)
	}
}

// TestListingRetention covers the daily retention job: a reminder on day 23,
// drafts past their 30-day lifetime deleted only after it (an edit resets
// both), newer drafts kept, and photos uploaded but never added to their
// listing removed after a day with their files.
func TestListingRetention(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	content := listingContent(e.Clock.Now().Add(48 * time.Hour))
	old := owner.Do(http.MethodPost, "/me/listings", content, "").Must(t, http.StatusOK).Body["id"].(string)
	edited := owner.Do(http.MethodPost, "/me/listings", content, "").Must(t, http.StatusOK).Body["id"].(string)
	reminders := func() int {
		n := 0
		for _, m := range e.Mail.Sent {
			if m.To == "owner@example.com" && m.Subject == "Your draft listing will be deleted soon" {
				n++
			}
		}
		return n
	}

	// Day 23 (LIST-13): a reminder for each untouched draft, nothing deleted.
	e.Advance(23*24*time.Hour + time.Hour)
	e.Periodic(listing.RetentionArgs{})
	if n := reminders(); n != 2 {
		t.Fatalf("%d draft reminders on day 23, want 2", n)
	}
	e.Periodic(listing.RetentionArgs{})
	if n := reminders(); n != 2 {
		t.Fatalf("a draft was reminded twice: %d", n)
	}
	// Editing a draft resets its clock.
	content["name"] = "Lake View Residency Annexe"
	owner.Do(http.MethodPatch, "/me/listings/"+edited, content, "").Must(t, http.StatusOK)

	e.Advance(6 * 24 * time.Hour) // day 29
	content = listingContent(e.Clock.Now().Add(48 * time.Hour))
	fresh := owner.Do(http.MethodPost, "/me/listings", content, "").Must(t, http.StatusOK).Body["id"].(string)
	webp, err := os.ReadFile("../apptest/testdata/photo.webp")
	if err != nil {
		t.Fatal(err)
	}
	up := owner.Do(http.MethodPost, "/me/listings/"+fresh+"/photos/upload-urls",
		map[string]any{"photos": []map[string]any{{"bytes": len(webp), "contentType": "image/webp", "label": "mainRoom"}}}, "").Must(t, http.StatusOK)
	slot := up.Body["uploads"].([]any)[0].(map[string]any)
	e.Store.Upload(slot["uploadUrl"].(string), webp)
	e.Advance(10 * time.Second)
	e.RunJobs("photo.process")
	var uploadKey string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT upload_key FROM media.photos WHERE id = $1`, slot["photoId"]).Scan(&uploadKey); err != nil {
		t.Fatal(err)
	}

	// A draft older than the lifetime but never reminded is not deleted:
	// it is reminded first.
	late := owner.Do(http.MethodPost, "/me/listings", content, "").Must(t, http.StatusOK).Body["id"].(string)
	if _, err := e.App.D.Pool.Exec(context.Background(), `UPDATE listing.listings SET updated_at = $2 WHERE id = $1`,
		late, e.Clock.Now().AddDate(0, 0, -40)); err != nil {
		t.Fatal(err)
	}

	// Day 31: the old draft is past 30 days and was reminded a week ago; the
	// photo was never added to the fresh draft.
	e.Advance(2 * 24 * time.Hour)
	e.Periodic(listing.RetentionArgs{})
	status := func(lid string) string {
		var s string
		if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT status FROM listing.listings WHERE id = $1`, lid).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := status(old); s != "deleted" {
		t.Fatalf("expired draft: %s", s)
	}
	if s := status(fresh); s != "draft" {
		t.Fatalf("fresh draft: %s", s)
	}
	if s := status(edited); s != "draft" {
		t.Fatalf("a draft edited after its reminder was deleted: %s", s)
	}
	if s := status(late); s != "draft" || reminders() != 3 {
		t.Fatalf("a draft never reminded was deleted (%s) or not reminded (%d)", s, reminders())
	}
	var photos int
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM media.photos WHERE listing_id = $1`, fresh).Scan(&photos); err != nil {
		t.Fatal(err)
	}
	if photos != 0 || e.Store.Has("uploads", uploadKey) {
		t.Fatalf("orphan photo kept: %d rows, upload present %v", photos, e.Store.Has("uploads", uploadKey))
	}
}
