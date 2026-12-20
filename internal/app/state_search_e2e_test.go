package app_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// TestStateSearch: every search needs a place; the search area picker
// offers the popular cities and every state; a state search lists that
// state's homes only (by its own index), and a new listing appears in it at
// once (its cached results are invalidated).
func TestStateSearch(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	guest := e.Client("/v1")

	// No place: refused with a field message, never a search of all India.
	r := guest.Do(http.MethodGet, "/listings/search?rentMaxPaise=2000000", nil, "")
	if r.Status != http.StatusUnprocessableEntity || field(r, "placeId") == "" {
		t.Fatalf("a search with no place: %d %s", r.Status, r.Raw)
	}
	guest.Do(http.MethodGet, "/listings/search/count?bhk=bhk2", nil, "").Must(t, http.StatusUnprocessableEntity)
	// A state has no centre: distance sorts need a city, area or Near me.
	r = guest.Do(http.MethodGet, "/listings/search?placeId=state:west-bengal&sort=nearest", nil, "")
	if r.Status != http.StatusUnprocessableEntity || field(r, "sort") == "" {
		t.Fatalf("nearest within a state: %d %s", r.Status, r.Raw)
	}

	// The picker: popular cities first, then all 36 states and union territories.
	regions := guest.Do(http.MethodGet, "/locations/regions", nil, "").Must(t, http.StatusOK)
	cities := regions.Body["primeCities"].([]any)
	states := regions.Body["states"].([]any)
	if len(cities) != 1 || cities[0].(map[string]any)["name"] != "Kolkata" || len(states) != 36 {
		t.Fatalf("regions: %s", regions.Raw)
	}
	wb := map[string]any{}
	for _, s := range states {
		if m := s.(map[string]any); m["id"] == "state:west-bengal" {
			wb = m
		}
	}
	if wb["name"] != "West Bengal" || wb["kind"] != "state" {
		t.Fatalf("West Bengal: %v", wb)
	}
	// Typing a state finds it too.
	sug := guest.Do(http.MethodGet, "/locations/suggest?q=west%20beng", nil, "").Must(t, http.StatusOK)
	found := false
	for _, p := range sug.Body["items"].([]any) {
		found = found || p.(map[string]any)["id"] == "state:west-bengal"
	}
	if !found {
		t.Fatalf("suggestions for a state: %s", sug.Raw)
	}

	// Empty at first, and the empty page is cached as a snapshot.
	empty := guest.Do(http.MethodGet, "/listings/search?placeId=state:west-bengal", nil, "").Must(t, http.StatusOK)
	if empty.Body["total"].(float64) != 0 {
		t.Fatalf("before any listing: %s", empty.Raw)
	}
	owner := signUp(t, e, "owner", "ria@example.com", "Ria Sen")
	id := publishListing(t, e, owner, "Ria Sen")
	var stateID string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT state_id FROM search.listing_search WHERE listing_id = $1`, id).
		Scan(&stateID); err != nil || stateID != "state:west-bengal" {
		t.Fatalf("stored state: %q %v", stateID, err)
	}
	e.Advance(2 * time.Second) // past the 1-second edge cache
	res := guest.Do(http.MethodGet, "/listings/search?placeId=state:west-bengal", nil, "").Must(t, http.StatusOK)
	if items := res.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != id {
		t.Fatalf("state search after publishing: %s", res.Raw)
	}
	count := guest.Do(http.MethodGet, "/listings/search/count?placeId=state:west-bengal", nil, "").Must(t, http.StatusOK)
	if count.Body["total"].(float64) != 1 {
		t.Fatalf("state count: %s", count.Raw)
	}
	// Another state does not list it.
	other := guest.Do(http.MethodGet, "/listings/search?placeId=state:maharashtra", nil, "").Must(t, http.StatusOK)
	if other.Body["total"].(float64) != 0 {
		t.Fatalf("another state: %s", other.Raw)
	}
}

// field is the message for one field of a validation error.
func field(r *apptest.Response, name string) string {
	errBody, _ := r.Body["error"].(map[string]any)
	fields, _ := errBody["fields"].(map[string]any)
	msg, _ := fields[name].(string)
	return msg
}
