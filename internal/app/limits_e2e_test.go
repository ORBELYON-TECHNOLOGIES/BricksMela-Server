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

// TestDailyLimitsAndHiddenAddress covers the limits that need many requests
// to reach: LIST-13 (the 21st new listing of the day is refused with a clear
// message), BR-13 / ACCESS-04 fair use (Show number, Tag and detail views per
// tenant per day, reset at midnight IST, a refused view never counted for the
// owner) and LIST-14 (with 'Show full address' off, nobody but the publisher
// receives the full address).
func TestDailyLimitsAndHiddenAddress(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	e.Set(settings.RateScrape, 1000)
	ctx := context.Background()
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")

	// LIST-13: 20 new listings a day by default (one made above), the 21st refused.
	if got := e.App.D.S().Int(settings.NewListingsPerDay); got != 20 {
		t.Fatalf("default new listings per day %d, want 20", got)
	}
	draft := listingContent(e.Clock.Now().Add(48 * time.Hour))
	for i := 2; i <= 20; i++ {
		owner.Do(http.MethodPost, "/me/listings", draft, "").Must(t, http.StatusOK)
	}
	r := owner.Do(http.MethodPost, "/me/listings", draft, "")
	if r.Code() != "DAILY_LIMIT" || r.Status != http.StatusTooManyRequests || !strings.Contains(string(r.Raw), "up to 20 new listings a day") {
		t.Fatalf("21st listing of the day: %d %s", r.Status, r.Raw)
	}

	// LIST-14: the publisher hides the full address.
	content := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK).Body["content"].(map[string]any)
	addr := content["address"].(map[string]any)
	addr["showFullAddress"] = false
	addr["street"] = "Lake Road"
	addr["floorLabel"] = "Third floor"
	addr["directions"] = "Blue gate after the temple"
	owner.Do(http.MethodPatch, "/me/listings/"+id, content, "").Must(t, http.StatusOK)

	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	full := tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	if full.Body["access"] != "full" {
		t.Fatalf("subscriber details: %s", full.Raw)
	}
	for _, secret := range []string{"12 Lake Road", "Block AB", "Lake Road", "Third floor", "Blue gate"} {
		if strings.Contains(string(full.Raw), secret) {
			t.Fatalf("hidden address part %q sent to a subscriber: %s", secret, full.Raw)
		}
	}
	got := full.Body["listing"].(map[string]any)["content"].(map[string]any)["address"].(map[string]any)
	if got["locality"] != "Salt Lake" || got["landmark"] != "Near City Centre" {
		t.Fatalf("locality and landmark must stay: %v", got)
	}
	// The publisher still sees everything.
	if mine := owner.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK); !strings.Contains(string(mine.Raw), "12 Lake Road") {
		t.Fatalf("publisher's own view lost the address: %s", mine.Raw)
	}

	// Fair use, with small limits so the edge is quick to reach.
	e.Set(settings.FairDetailViews, 10)
	e.Set(settings.FairShowNumber, 2)
	e.Set(settings.FairTags, 1)
	views := func() int {
		t.Helper()
		e.App.D.Recorder.Flush(ctx)
		var n int
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT coalesce(sum(views), 0) FROM analytics.daily_stats WHERE listing_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := views()
	for i := 2; i <= 10; i++ { // the view above was the first of 10
		tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	}
	r = tenant.Do(http.MethodGet, "/listings/"+id, nil, "")
	if r.Code() != "FAIR_USE_EXCEEDED" || r.Status != http.StatusTooManyRequests {
		t.Fatalf("11th detail view: %d %s", r.Status, r.Raw)
	}
	if after := views(); after != before+9 {
		t.Fatalf("owner analytics counted %d views for 9 shown (a refused view is not a view)", after-before)
	}
	for i := 1; i <= 2; i++ {
		tenant.Do(http.MethodPost, "/listings/"+id+"/reveal-number", nil, "").Must(t, http.StatusOK)
	}
	if r := tenant.Do(http.MethodPost, "/listings/"+id+"/reveal-number", nil, ""); r.Code() != "FAIR_USE_EXCEEDED" {
		t.Fatalf("3rd Show number: %s", r.Raw)
	}
	verifyWhatsApp(t, e, tenant, "9123456780")
	tagBody := map[string]any{"shareCall": true, "shareWhatsApp": false, "consent": true}
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", tagBody, apptest.Key()).Must(t, http.StatusOK)
	tenant.Do(http.MethodDelete, "/listings/"+id+"/tag", nil, "").Must(t, http.StatusNoContent)
	if r := tenant.Do(http.MethodPost, "/listings/"+id+"/tag", tagBody, apptest.Key()); r.Code() != "FAIR_USE_EXCEEDED" {
		t.Fatalf("2nd Tag of the day: %s", r.Raw)
	}
	// A new IST day resets every limit (midnight IST is 18:30 UTC).
	now := e.Clock.Now().UTC()
	next := time.Date(now.Year(), now.Month(), now.Day(), 18, 31, 0, 0, time.UTC)
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	e.Advance(next.Sub(now))
	tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	tenant.Do(http.MethodPost, "/listings/"+id+"/reveal-number", nil, "").Must(t, http.StatusOK)
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", tagBody, apptest.Key()).Must(t, http.StatusOK)
}
