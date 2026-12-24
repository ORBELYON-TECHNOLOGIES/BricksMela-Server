package app_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
)

const saltLake = "loc:01936b2f-0000-7000-8000-00000000a001"

// TestSearchExtras covers the search features around results: the spoken
// query parser (SEARCH-12), helpers, recent and saved searches with alerts
// (SEARCH-10/16), and Featured listings (SEARCH-18).
func TestSearchExtras(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")

	// "PG near Salt Lake under 8000" becomes a place and filters.
	p := tenant.Do(http.MethodGet, "/search/parse?q="+url.QueryEscape("PG near Salt Lake under 8000"), nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(p.Raw), "pg") || !strings.Contains(string(p.Raw), "800000") || !strings.Contains(string(p.Raw), saltLake) {
		t.Fatalf("parse: %s", p.Raw)
	}
	if r := tenant.Do(http.MethodGet, "/search/parse?q="+url.QueryEscape(strings.Repeat("x", 400)), nil, ""); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("an overlong phrase: %d %s", r.Status, r.Raw)
	}
	tenant.Do(http.MethodGet, "/search/helpers?city=01936b2f-0000-7000-8000-00000000c001", nil, "").Must(t, http.StatusOK)

	// Recent searches remember places and can be cleared.
	tenant.Do(http.MethodGet, "/listings/search?placeId="+saltLake, nil, "").Must(t, http.StatusOK)
	// Saved in the background, so a search never waits for it.
	var recent *apptest.Response
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if recent = tenant.Do(http.MethodGet, "/me/recent-searches", nil, "").Must(t, http.StatusOK); strings.Contains(string(recent.Raw), saltLake) {
			break
		}
	}
	if !strings.Contains(string(recent.Raw), saltLake) {
		t.Fatalf("recent: %s", recent.Raw)
	}
	tenant.Do(http.MethodDelete, "/me/recent-searches", nil, "").Must(t, http.StatusNoContent)
	if r := tenant.Do(http.MethodGet, "/me/recent-searches", nil, "").Must(t, http.StatusOK); strings.Contains(string(r.Raw), saltLake) {
		t.Fatalf("recent after clearing: %s", r.Raw)
	}

	// A saved search alerts the tenant when a matching listing goes live.
	saved := tenant.Do(http.MethodPost, "/me/saved-searches", map[string]any{"query": map[string]any{
		"place": map[string]any{"id": saltLake}, "radiusKm": 5, "sort": "bestMatch", "filters": map[string]any{}}}, "").
		Must(t, http.StatusOK)
	savedID, _ := saved.Body["id"].(string)
	if savedID == "" {
		t.Fatalf("save: %s", saved.Raw)
	}
	if r := tenant.Do(http.MethodPost, "/me/saved-searches", map[string]any{"query": map[string]any{
		"place": map[string]any{"id": "loc:nowhere"}}}, ""); r.Status == http.StatusOK {
		t.Fatalf("a saved search for an unknown place: %s", r.Raw)
	}
	tenant.Do(http.MethodPost, "/me/devices", map[string]string{"pushToken": "fcm-tenant-phone", "platform": "android"}, "").
		Must(t, http.StatusNoContent)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	e.Advance(10 * time.Second) // alerts go out a few seconds after go-live
	e.RunJobs()
	found := false
	for _, m := range e.Push.Sent {
		if m.Token == "fcm-tenant-phone" && m.Data["listingId"] == id && m.Data["savedSearchId"] == savedID {
			found = true
		}
	}
	if !found {
		t.Fatalf("no saved-search alert among %+v", e.Push.Sent)
	}
	// The app opens the listing from the type and the listing named beside it.
	for _, m := range e.Push.Sent {
		if m.Data["savedSearchId"] != "" && (m.Data["type"] != "savedSearch" || m.Data["listingId"] == "") {
			t.Fatalf("saved-search alert without its type or listing: %+v", m.Data)
		}
	}
	list := tenant.Do(http.MethodGet, "/me/saved-searches", nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(list.Raw), savedID) {
		t.Fatalf("saved list: %s", list.Raw)
	}
	tenant.Do(http.MethodDelete, "/me/saved-searches", map[string]string{"id": savedID}, "").Must(t, http.StatusNoContent)

	// Featured (Boost, SEARCH-18): a boosted listing matching the search is
	// shown first and marked Featured.
	e.Set(settings.FeatureBoost, true)
	if _, err := e.App.D.Pool.Exec(context.Background(), `INSERT INTO billing.prices (plan_code, version, price_paise, shown_paise, valid_from)
		VALUES ('boost7', 1, 9900, 9900, '2026-01-01T00:00:00Z'); UPDATE billing.plans SET active = true WHERE code = 'boost7'`); err != nil {
		t.Fatal(err)
	}
	o := owner.Do(http.MethodPost, "/me/listings/"+id+"/boost", online(map[string]any{"planCode": "boost7"}), apptest.Key()).
		Must(t, http.StatusOK)
	payOrder(t, e, owner, o)
	e.RunJobs()
	res := tenant.Do(http.MethodGet, "/listings/search?placeId="+saltLake, nil, "").Must(t, http.StatusOK)
	items := res.Body["items"].([]any)
	if len(items) == 0 || items[0].(map[string]any)["featured"] != true {
		t.Fatalf("featured: %s", res.Raw)
	}
}
