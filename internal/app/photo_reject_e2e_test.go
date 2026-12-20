package app_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// TestPhotoUploadRejected covers MEDIA-04 and SEC-11: an upload that is not
// the announced WebP is refused and its file deleted; a photo never
// uploaded is refused once its upload window has passed. Neither joins the
// listing.
func TestPhotoUploadRejected(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	draft := owner.Do(http.MethodPost, "/me/listings", listingContent(e.Clock.Now().Add(48*time.Hour)), "").Must(t, http.StatusOK)
	id := draft.Body["id"].(string)
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 200))
	slots := owner.Do(http.MethodPost, "/me/listings/"+id+"/photos/upload-urls", map[string]any{"photos": []map[string]any{
		{"bytes": len(png), "contentType": "image/webp", "label": "mainRoom"},
		{"bytes": 5000, "contentType": "image/webp", "label": "kitchen"},
	}}, "").Must(t, http.StatusOK).Body["uploads"].([]any)
	bad, never := slots[0].(map[string]any), slots[1].(map[string]any)
	e.Store.Upload(bad["uploadUrl"].(string), png)
	// Both checked after the upload window (10 minutes + 5) has passed.
	e.Advance(20 * time.Minute)
	e.RunJobs("photo.process")
	photo := func(id string) (string, string) {
		t.Helper()
		var state, reason string
		if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT state, coalesce(flag_reason, '') FROM media.photos WHERE id = $1`, id).
			Scan(&state, &reason); err != nil {
			t.Fatal(err)
		}
		return state, reason
	}
	if state, reason := photo(bad["photoId"].(string)); state != "rejected" || reason != "not a valid WebP photo" {
		t.Fatalf("a PNG sent as WebP: %s %q", state, reason)
	}
	key := strings.TrimSuffix(strings.TrimPrefix(bad["uploadUrl"].(string), "https://r2.test/uploads/"), "?signed=put")
	if e.Store.Has("uploads", key) {
		t.Fatal("the refused upload was kept")
	}
	if state, reason := photo(never["photoId"].(string)); state != "rejected" || reason != "not uploaded" {
		t.Fatalf("a photo never uploaded: %s %q", state, reason)
	}
	// Neither can be placed in the listing.
	content := listingContent(e.Clock.Now().Add(48 * time.Hour))
	content["photos"] = []map[string]any{{"id": bad["photoId"], "label": "mainRoom", "isCover": true}}
	saved := owner.Do(http.MethodPatch, "/me/listings/"+id, content, "")
	if saved.Status == http.StatusOK {
		if photos, _ := saved.Body["content"].(map[string]any)["photos"].([]any); len(photos) != 0 {
			t.Fatalf("a refused photo joined the listing: %v", photos)
		}
	}
}
