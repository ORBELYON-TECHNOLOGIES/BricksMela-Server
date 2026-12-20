package app_test

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/image/webp"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/providers/safety"
)

// queueFlags reads a listing's moderation flags and auto-live time.
func queueFlags(t *testing.T, e *apptest.Env, listingID string) ([]string, *time.Time) {
	t.Helper()
	var flags []string
	var at *time.Time
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT flags, auto_live_at FROM moderation.queue WHERE listing_id = $1`,
		listingID).Scan(&flags, &at); err != nil {
		t.Fatal(err)
	}
	return flags, at
}

// TestPhotoThumbnailsAndSafety covers MEDIA-05 (a 400 px thumbnail stored with
// the main photo, the cover's thumbnail public for cards) and MEDIA-07 (no
// photo goes live before the nudity and text checks).
func TestPhotoThumbnailsAndSafety(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)

	// A clean photo: the listing goes live after the usual wait.
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	e.RunJobs("listing.coverSync")
	var objectKey, thumbKey, status string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT object_key, thumb_key, safety_status FROM media.photos WHERE listing_id = $1`, id).
		Scan(&objectKey, &thumbKey, &status); err != nil {
		t.Fatal(err)
	}
	if status != "ok" || thumbKey != listing.ThumbKey(objectKey) {
		t.Fatalf("photo: %s %s %s", objectKey, thumbKey, status)
	}
	thumb, err := e.Store.Get(context.Background(), "private", thumbKey, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := webp.DecodeConfig(bytes.NewReader(thumb))
	if err != nil {
		t.Fatalf("thumbnail is not WebP: %v", err)
	}
	if max(cfg.Width, cfg.Height) != 400 || len(thumb) > 30*1024 {
		t.Fatalf("thumbnail %dx%d, %d bytes", cfg.Width, cfg.Height, len(thumb))
	}
	// Cards use the cover's public thumbnail; no other photo is public.
	card := e.Client("/v1").Do(http.MethodGet, "/listings/search?placeId=loc:01936b2f-0000-7000-8000-00000000a001", nil, "").
		Must(t, http.StatusOK).Body["items"].([]any)[0].(map[string]any)
	cover, _ := card["coverUrl"].(string)
	coverThumb, _ := card["coverThumbUrl"].(string)
	if !strings.HasSuffix(coverThumb, "-thumb.webp") || strings.TrimSuffix(coverThumb, "-thumb.webp")+".webp" != cover {
		t.Fatalf("card images: %s %s", cover, coverThumb)
	}
	if !e.Store.Has("public", strings.TrimPrefix(coverThumb, "https://cdn.test/")) {
		t.Fatal("the cover thumbnail was not published")
	}

	// A photo the model finds nude holds the listing for a moderator.
	e.Safety.Set(safety.Result{NSFW: 0.93}, false)
	second := signUp(t, e, "owner", "rina@example.com", "Rina Das")
	nude := submitListing(t, e, second, "Rina Das", "9830098300")
	e.Advance(61 * time.Minute)
	e.RunJobs()
	if flags, at := queueFlags(t, e, nude); !slices.Contains(flags, "photoSafety") || at != nil {
		t.Fatalf("nude photo: flags %v, auto-live %v", flags, at)
	}
	var reason string
	_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT flag_reason FROM media.photos WHERE listing_id = $1`, nude).Scan(&reason)
	if reason != "nudity" {
		t.Fatalf("reason %q", reason)
	}
	if mine := second.Do(http.MethodGet, "/me/listings/"+nude, nil, "").Must(t, http.StatusOK); mine.Body["status"] != "pendingReview" {
		t.Fatalf("a flagged listing went live: %s", mine.Body["status"])
	}

	// Text with a phone number in a photo is flagged too.
	e.Safety.Set(safety.Result{NSFW: 0.01, Text: "TO-LET call 98300 12345"}, false)
	third := signUp(t, e, "owner", "amit@example.com", "Amit Roy")
	texty := submitListing(t, e, third, "Amit Roy", "9830077700")
	e.Advance(61 * time.Minute)
	e.RunJobs()
	if flags, _ := queueFlags(t, e, texty); !slices.Contains(flags, "photoSafety") {
		t.Fatalf("contact text: flags %v", flags)
	}

	// The service is down: the photo stays unchecked and the listing waits;
	// when the service is back, the check finishes and the listing goes live.
	e.Safety.Set(safety.Result{NSFW: 0.02}, true)
	e.MayFail = map[string]bool{"photo.safety": true}
	fourth := signUp(t, e, "owner", "neha@example.com", "Neha Sen")
	held := submitListing(t, e, fourth, "Neha Sen", "9830066600")
	e.Advance(61 * time.Minute)
	e.RunJobs()
	if flags, at := queueFlags(t, e, held); !slices.Contains(flags, "photoSafetyPending") || at != nil {
		t.Fatalf("service down: flags %v, auto-live %v", flags, at)
	}
	if mine := fourth.Do(http.MethodGet, "/me/listings/"+held, nil, "").Must(t, http.StatusOK); mine.Body["status"] != "pendingReview" {
		t.Fatalf("an unchecked listing went live: %s", mine.Body["status"])
	}
	if !slices.Contains(e.Failed, "photo.safety") {
		t.Fatal("the safety check should have failed while the service was down")
	}
	// River retries the failed check with back-off; here the retry is queued
	// by hand once the service is back.
	e.Safety.Set(safety.Result{NSFW: 0.02}, false)
	var photoID string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT id::text FROM media.photos WHERE listing_id = $1`, held).Scan(&photoID); err != nil {
		t.Fatal(err)
	}
	if err := e.App.D.Jobs.Insert(context.Background(), listing.PhotoSafetyArgs{PhotoID: photoID}, nil); err != nil {
		t.Fatal(err)
	}
	e.RunJobs()
	// The photo is now checked and the listing's safety flags are gone. (It
	// still waits here only because every test listing shares one address
	// and photo, which the duplicate checks rightly flag.)
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT safety_status FROM media.photos WHERE id = $1`, photoID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if flags, _ := queueFlags(t, e, held); status != "ok" || slices.Contains(flags, "photoSafetyPending") || slices.Contains(flags, "photoSafety") {
		t.Fatalf("after the service came back: photo %s, flags %v", status, flags)
	}
}

func TestSafetyReason(t *testing.T) {
	for _, c := range []struct {
		r    safety.Result
		want string
	}{
		{safety.Result{NSFW: 0.80}, "nudity"},
		{safety.Result{NSFW: 0.79}, ""},
		{safety.Result{NSFW: 0.1, Text: "write to owner@mail.com"}, "contactText"},
		{safety.Result{NSFW: 0.1, Text: "www.example.com"}, "contactText"},
		{safety.Result{NSFW: 0.1, Text: "2 BHK Lake View"}, ""},
	} {
		if got := listing.SafetyReason(c.r, 80); got != c.want {
			t.Errorf("%+v: %q, want %q", c.r, got, c.want)
		}
	}
}
