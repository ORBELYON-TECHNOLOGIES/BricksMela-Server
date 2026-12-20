package app_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
)

// TestPublicAppFixtures (MAINT-01) records what the server really answers to
// the reads (and the writes whose answers it decodes) the public app makes.
// The app's bm_api tests decode this file with the app's own client, so a
// renamed or retyped field fails one side or the other: this test fails when
// the answers no longer have the recorded shape, and the app's tests fail
// when the app no longer reads them.
// Refresh after a deliberate API change: BM_WRITE_FIXTURES=1 go test ./internal/app -run TestPublicAppFixtures
func TestPublicAppFixtures(t *testing.T) {
	appFixtures := publicAppFile(t, "packages/bm_api/test/fixtures/app_api.json")
	e := apptest.New(t)
	seedPlace(t, e)
	e.Set(settings.RateScrape, 1000)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	e.RunJobs("listing.coverSync")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9123456780")
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	written(t, super.c.Do(http.MethodPost, "/content/legal", map[string]any{"type": "terms", "title": "Terms of use", "material": false,
		"sections": []map[string]string{{"heading": "1. Use", "body": "Renting only."}}, "totp": super.totp(e)}, ""))
	written(t, super.c.Do(http.MethodPost, "/content/faq", map[string]any{"category": "payments", "question": "How do refunds work?",
		"answer": "Refunds go back to the original payment method.", "published": true}, ""))
	guest := e.Client("/v1")
	city := "01936b2f-0000-7000-8000-00000000c001"
	loc := "placeId=loc:01936b2f-0000-7000-8000-00000000a001&radiusKm=5"

	record := map[string]json.RawMessage{}
	do := func(key string, c *apptest.Client, method, path string, body any, idem string, status int) *apptest.Response {
		t.Helper()
		r := c.Do(method, path, body, idem).Must(t, status)
		record[key] = r.Raw
		return r
	}
	get := func(key string, c *apptest.Client, path string) *apptest.Response {
		t.Helper()
		return do(key, c, http.MethodGet, path, nil, "", http.StatusOK)
	}

	// Guests: configuration, catalogue, places, search and the free preview.
	get("GET /config", guest, "/config")
	get("GET /catalog/amenities", guest, "/catalog/amenities")
	get("GET /plans", guest, "/plans?audience=tenant")
	get("GET /locations/suggest", guest, "/locations/suggest?q=salt")
	get("GET /locations/pincodes/700091", guest, "/locations/pincodes/700091")
	get("GET /locations/regions", guest, "/locations/regions")
	get("GET /search/helpers", guest, "/search/helpers?cityId="+city)
	get("GET /search/parse", guest, "/search/parse?q=PG+near+Salt+Lake+under+8000")
	get("GET /search/suggest", guest, "/search/suggest?q=PG+near+Salt+Lake+under+8000")
	get("GET /listings/search", guest, "/listings/search?"+loc)
	get("GET /listings/search/count", guest, "/listings/search/count?"+loc)
	get("GET /listings/{id} (preview)", guest, "/listings/"+id)
	get("GET /help/faq", guest, "/help/faq?q=")
	get("GET /legal/terms", guest, "/legal/terms")
	get("GET /support/categories", guest, "/support/categories")

	// Sign-in by email code, as the app does it (tokens replaced: they are signed with test keys).
	verify := guest.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "signIn", "email": "tina@example.com"}, apptest.Key())
	verify.Must(t, http.StatusNoContent)
	v := guest.Do(http.MethodPost, "/auth/email/verify", map[string]any{"email": "tina@example.com", "code": e.Mail.Code("tina@example.com")}, "").
		Must(t, http.StatusOK)
	record["POST /auth/email/verify"] = redact(t, v.Raw, "accessToken", "refreshToken")
	get("GET /listings/{id}", tenant, "/listings/"+id)
	do("POST /listings/{id}/reveal-number", tenant, http.MethodPost, "/listings/"+id+"/reveal-number", nil, "", http.StatusOK)
	tenant.Do(http.MethodPost, "/me/favourites", map[string]any{"listingId": id}, "").Must(t, http.StatusNoContent)
	get("GET /me", tenant, "/me")
	get("GET /me/favourites", tenant, "/me/favourites")
	get("GET /me/compare", tenant, "/me/compare?ids="+id)
	get("GET /me/recently-viewed", tenant, "/me/recently-viewed")
	tenant.Do(http.MethodGet, "/listings/search?"+loc, nil, "").Must(t, http.StatusOK)
	e.RunJobs()
	get("GET /me/recent-searches", tenant, "/me/recent-searches")
	do("POST /me/saved-searches", tenant, http.MethodPost, "/me/saved-searches", map[string]any{"query": map[string]any{
		"place":    map[string]any{"id": "loc:01936b2f-0000-7000-8000-00000000a001", "name": "Salt Lake", "kind": "locality", "city": "Kolkata"},
		"radiusKm": 5, "sort": "bestMatch", "filters": map[string]any{"bhk": []string{"bhk2"}}}}, "", http.StatusOK)
	get("GET /me/saved-searches", tenant, "/me/saved-searches")
	do("POST /listings/{id}/tag", tenant, http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "shareWhatsApp": true,
		"message": "Can I visit on Sunday?", "consent": true}, apptest.Key(), http.StatusOK)
	get("GET /me/dashboard/tagged", tenant, "/me/dashboard/tagged")
	review := do("POST /listings/{id}/reviews", tenant, http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": 4,
		"text": "Bright rooms and a helpful owner."}, "", http.StatusOK)
	get("GET /me/subscriptions", tenant, "/me/subscriptions?audience=tenant")
	get("GET /me/invoices", tenant, "/me/invoices")
	get("GET /me/notifications", tenant, "/me/notifications")
	do("POST /promo/validate", tenant, http.MethodPost, "/promo/validate", map[string]any{"planCode": "tenant30"}, "", http.StatusOK)
	ensureNumber(t, e, tenant)
	do("POST /orders", tenant, http.MethodPost, "/orders", online(map[string]any{"planCode": "tenant30", "autoRenew": false,
		"billingPincode": "700091"}), apptest.Key(), http.StatusOK)
	do("POST /support/tickets", tenant, http.MethodPost, "/support/tickets", map[string]any{"category": "other",
		"message": "How do I change my plan?"}, apptest.Key(), http.StatusOK)
	get("GET /support/tickets", tenant, "/support/tickets")

	// The publisher.
	get("GET /me/listings", owner, "/me/listings")
	get("GET /me/listings/{id}", owner, "/me/listings/"+id)
	get("GET /me/listings/{id}/documents", owner, "/me/listings/"+id+"/documents")
	get("GET /me/declaration", owner, "/me/declaration")
	get("GET /me/kyc", owner, "/me/kyc")
	do("POST /reviews/{id}/reply", owner, http.MethodPost, "/reviews/"+review.Body["id"].(string)+"/reply",
		map[string]any{"text": "Thank you, Tina."}, "", http.StatusOK)
	e.App.D.Recorder.Flush(t.Context())
	get("GET /me/dashboard/overview", owner, "/me/dashboard/overview")
	get("GET /me/dashboard/analytics", owner, "/me/dashboard/analytics?days=7")
	get("GET /me/dashboard/reviews", owner, "/me/dashboard/reviews")
	get("GET /me/dashboard/leads", owner, "/me/dashboard/leads")
	do("POST /me/listings", owner, http.MethodPost, "/me/listings", map[string]any{"category": "flat", "name": "Second Home"}, "", http.StatusOK)

	for key, raw := range record {
		if !json.Valid(raw) {
			t.Fatalf("%s: not JSON", key)
		}
	}
	out, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("BM_WRITE_FIXTURES") == "1" {
		if err := os.MkdirAll(filepath.Dir(appFixtures), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(appFixtures, append(out, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d answers)", appFixtures, len(record))
		return
	}
	old, err := os.ReadFile(appFixtures)
	if err != nil {
		t.Fatalf("no app fixtures (%v); create them with BM_WRITE_FIXTURES=1", err)
	}
	var stored map[string]json.RawMessage
	if err := json.Unmarshal(old, &stored); err != nil {
		t.Fatal(err)
	}
	for key := range record {
		if _, ok := stored[key]; !ok {
			t.Errorf("%s is not in the fixtures; refresh them with BM_WRITE_FIXTURES=1", key)
		}
	}
	for key, raw := range stored {
		now, ok := record[key]
		if !ok {
			t.Errorf("%s is no longer recorded", key)
			continue
		}
		if a, b := shape(t, raw), shape(t, now); a != b {
			t.Errorf("%s changed shape; if deliberate, refresh with BM_WRITE_FIXTURES=1 and update the app.\nrecorded:\n%s\nnow:\n%s", key, a, b)
		}
	}
}
