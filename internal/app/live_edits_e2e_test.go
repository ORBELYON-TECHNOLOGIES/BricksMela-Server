package app_test

import (
	"maps"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/providers/safety"
)

// liveListing publishes a listing and returns its ID with the content it
// was published with, for edits.
func liveListing(t *testing.T, e *apptest.Env, owner *apptest.Client, ownerName string) (string, map[string]any) {
	t.Helper()
	content := listingContent(e.Clock.Now().Add(48 * time.Hour))
	id := submitListingContent(t, e, owner, ownerName, "9830012345", content)
	e.Advance(61 * time.Minute)
	e.RunJobs()
	if got := listingStatus(t, e, id); got != "live" {
		t.Fatalf("status after the auto-live wait: %s", got)
	}
	return id, content
}

// tenantPhotos are the photos a subscribed tenant is shown for a listing.
func tenantPhotos(t *testing.T, tenant *apptest.Client, id string) []any {
	t.Helper()
	d := tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	if d.Body["access"] != "full" {
		t.Fatalf("the tenant has no plan: %s", d.Raw)
	}
	photos, _ := d.Body["listing"].(map[string]any)["content"].(map[string]any)["photos"].([]any)
	return photos
}

// TestEditsToALiveListingAreChecked covers the edits to a published listing
// that apply at once, with no moderator in between. The listing stays
// complete, and wording that would hold a new listing for review is refused.
//
// Before, such an edit was stored as sent: the last photo or the rent could
// be removed from a listing in search, and a phone number could be put in
// its name.
func TestEditsToALiveListingAreChecked(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id, content := liveListing(t, e, owner, "Sunil Ghosh")
	// Days later the date it became available lies in the past; an edit
	// that leaves the date alone is still accepted.
	e.Advance(4 * 24 * time.Hour)
	edit := func(change func(c map[string]any)) *apptest.Response {
		c := maps.Clone(content)
		change(c)
		return owner.Do(http.MethodPatch, "/me/listings/"+id, c, "")
	}
	edit(func(c map[string]any) { c["description"] = "Freshly painted, east facing." }).Must(t, http.StatusOK)

	if r := edit(func(c map[string]any) { c["photos"] = []any{} }); r.Status != http.StatusUnprocessableEntity || !strings.Contains(string(r.Raw), "photoMissing") {
		t.Fatalf("the last photo removed from a live listing: %d %s", r.Status, r.Raw)
	}
	if r := edit(func(c map[string]any) { delete(c, "rent") }); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("the rent removed from a live listing: %d %s", r.Status, r.Raw)
	}
	if r := edit(func(c map[string]any) { c["name"] = "Lake View call 9830012345" }); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("a phone number put in the name of a live listing: %d %s", r.Status, r.Raw)
	}
	mine := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK)
	c := mine.Body["content"].(map[string]any)
	if c["name"] != "Lake View Residency" || len(c["photos"].([]any)) != 1 || c["description"] != "Freshly painted, east facing." {
		t.Fatalf("the listing after the refused edits: %s", mine.Raw)
	}
	if got := listingStatus(t, e, id); got != "live" {
		t.Fatalf("status after the edits: %s", got)
	}
}

// TestPhotoAddedToALiveListingIsCheckedFirst covers a photo added to a
// published listing. Tenants are shown it once the safety check has passed,
// and never when the check flags it; the publisher sees it either way.
//
// Before, the photo was public as soon as it was uploaded.
func TestPhotoAddedToALiveListingIsCheckedFirst(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	buy(t, e, tenant, "tenant30")
	id, content := liveListing(t, e, owner, "Sunil Ghosh")
	if n := len(tenantPhotos(t, tenant, id)); n != 1 {
		t.Fatalf("photos shown before the edit: %d", n)
	}

	add := func() {
		t.Helper()
		webp, err := os.ReadFile("../apptest/testdata/photo.webp")
		if err != nil {
			t.Fatal(err)
		}
		up := owner.Do(http.MethodPost, "/me/listings/"+id+"/photos/upload-urls",
			map[string]any{"photos": []map[string]any{{"bytes": len(webp), "contentType": "image/webp", "label": "kitchen"}}}, "").Must(t, http.StatusOK)
		slot := up.Body["uploads"].([]any)[0].(map[string]any)
		e.Store.Upload(slot["uploadUrl"].(string), webp)
		e.Advance(10 * time.Second)
		e.RunJobs("photo.process")
		content["photos"] = append(content["photos"].([]map[string]any), map[string]any{"id": slot["photoId"], "label": "kitchen"})
		owner.Do(http.MethodPatch, "/me/listings/"+id, content, "").Must(t, http.StatusOK)
	}
	shown := func(want int, when string) {
		t.Helper()
		if n := len(tenantPhotos(t, tenant, id)); n != want {
			t.Fatalf("photos shown to a tenant %s: %d, want %d", when, n, want)
		}
	}

	// A photo the check passes.
	add()
	shown(1, "before the new photo is checked")
	e.RunJobs()
	shown(2, "after the check passed")

	// A photo the check flags.
	e.Safety.Set(safety.Result{NSFW: 0.99}, false)
	add()
	e.RunJobs()
	shown(2, "after the check flagged a photo")
	mine := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK)
	if n := len(mine.Body["content"].(map[string]any)["photos"].([]any)); n != 3 {
		t.Fatalf("photos the publisher sees: %d, want 3", n)
	}
}
