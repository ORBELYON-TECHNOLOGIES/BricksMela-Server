package app_test

import (
	"net/http"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// TestRedisOutage (STAB, REL): Redis holds rate limits, caches and blocks,
// not data. When it cannot be reached, reads keep working (uncounted and
// uncached), signed-in users keep working (revocation is then checked in the
// database, so a signed-out session stays out), and the actions that must
// not run unprotected (sign-in codes, Show number, Tag) are refused with 503
// and Retry-After, never 500.
func TestRedisOutage(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	// A second device, then signed out: its access token must stay refused.
	gone := signIn(t, e, "tina@example.com")
	gone.Do(http.MethodPost, "/auth/logout", nil, "").Must(t, http.StatusNoContent)

	e.StopRedis()
	guest := e.Client("/v1")
	city := "placeId=city:01936b2f-0000-7000-8000-00000000c001"
	for _, c := range []struct {
		name string
		who  *apptest.Client
		path string
	}{
		{"config", guest, "/config"},
		{"suggestions", guest, "/locations/suggest?q=salt"},
		{"search", guest, "/listings/search?" + city},
		{"live count", guest, "/listings/search/count?" + city},
		{"free preview", guest, "/listings/" + id},
		{"search helpers", guest, "/search/helpers?cityId=01936b2f-0000-7000-8000-00000000c001"},
		{"own profile", tenant, "/me"},
		{"subscriber details", tenant, "/listings/" + id},
		{"favourites", tenant, "/me/favourites"},
		{"publisher listings", owner, "/me/listings"},
	} {
		r := guest.Do(http.MethodGet, c.path, nil, "")
		if c.who != guest {
			r = c.who.Do(http.MethodGet, c.path, nil, "")
		}
		if r.Status != http.StatusOK {
			t.Fatalf("%s during a Redis outage: %d %s", c.name, r.Status, r.Raw)
		}
	}
	if r := tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK); r.Body["access"] != "full" {
		t.Fatalf("a subscriber lost access during the outage: %s", r.Raw)
	}
	if r := guest.Do(http.MethodGet, "/listings/search?"+city, nil, "").Must(t, http.StatusOK); r.Body["total"].(float64) != 1 {
		t.Fatalf("search without its cache: %s", r.Raw)
	}
	// Revocation still holds, now checked in the database.
	if r := gone.Do(http.MethodGet, "/me", nil, ""); r.Status != http.StatusUnauthorized {
		t.Fatalf("a signed-out session during the outage: %d %s", r.Status, r.Raw)
	}
	// Protected actions wait for Redis: 503 with Retry-After, never 500.
	for name, r := range map[string]*apptest.Response{
		"sign-in code": guest.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signIn", "email": "tina@example.com"}, apptest.Key()),
		"Show number":  tenant.Do(http.MethodPost, "/listings/"+id+"/reveal-number", nil, ""),
	} {
		if r.Status != http.StatusServiceUnavailable || r.Code() != "UNAVAILABLE" || r.Header.Get("Retry-After") == "" {
			t.Fatalf("%s during the outage: %d %s (Retry-After %q)", name, r.Status, r.Raw, r.Header.Get("Retry-After"))
		}
	}
}
