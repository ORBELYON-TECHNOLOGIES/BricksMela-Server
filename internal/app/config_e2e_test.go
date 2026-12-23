package app_test

import (
	"net/http"
	"slices"
	"testing"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/search"
)

// TestAppConfigAndCatalog covers the public app configuration (force update
// per client version), the category and amenity lists, and pre-building the
// most searched places (section 22.1).
func TestAppConfigAndCatalog(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	web := e.Client("/v1") // the harness sends X-Client-Version 1.0.0+1

	cfg := web.Do(http.MethodGet, "/config", nil, "").Must(t, http.StatusOK)
	if cfg.Body["forceUpdate"] != false || cfg.Body["supportEmail"] == nil {
		t.Fatalf("config: %s", cfg.Raw)
	}
	// The answer differs by client version: no shared cache may keep it.
	if cc := cfg.Header.Get("Cache-Control"); cc != "private, max-age=60" {
		t.Fatalf("config cache header: %q", cc)
	}
	e.Set(settings.MinAppVersion, "1.0.1")
	if r := web.Do(http.MethodGet, "/config", nil, "").Must(t, http.StatusOK); r.Body["forceUpdate"] != false {
		t.Fatalf("forced without the switch: %s", r.Raw)
	}
	e.Set(settings.ForceUpdate, true)
	if r := web.Do(http.MethodGet, "/config", nil, "").Must(t, http.StatusOK); r.Body["forceUpdate"] != true || r.Body["minAppVersion"] != "1.0.1" {
		t.Fatalf("old client not forced: %s", r.Raw)
	}
	e.Set(settings.MinAppVersion, "1.0.0")
	if r := web.Do(http.MethodGet, "/config", nil, "").Must(t, http.StatusOK); r.Body["forceUpdate"] != false {
		t.Fatalf("current client forced: %s", r.Raw)
	}

	// Categories follow the roommate switch.
	cats := func() []any {
		return web.Do(http.MethodGet, "/catalog/categories", nil, "").Must(t, http.StatusOK).Body["items"].([]any)
	}
	if !slices.Contains(cats(), any("roommate")) || !slices.Contains(cats(), any("flat")) {
		t.Fatalf("categories: %v", cats())
	}
	e.Set(settings.FeatureRoommateListings, false)
	if slices.Contains(cats(), any("roommate")) {
		t.Fatal("roommate listed while switched off")
	}
	am := web.Do(http.MethodGet, "/catalog/amenities", nil, "").Must(t, http.StatusOK)
	if len(am.Body["amenities"].([]any)) == 0 || am.Body["furnishingItems"] == nil {
		t.Fatalf("amenities: %s", am.Raw)
	}

	// The most searched places are pre-built; an empty place still works.
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	tenant.Do(http.MethodGet, "/listings/search?placeId=loc:01936b2f-0000-7000-8000-00000000a001", nil, "").Must(t, http.StatusOK)
	e.RunJobs()
	e.Periodic(search.WarmArgs{})
	tenant.Do(http.MethodGet, "/listings/search?placeId=loc:01936b2f-0000-7000-8000-00000000a001", nil, "").Must(t, http.StatusOK)
}
