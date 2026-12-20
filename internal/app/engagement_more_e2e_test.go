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

// TestEngagementRules covers the refusals and remaining flows of FAV-01,
// TAG-01..04, REV-01..03 and REP-01 (section 6.6): favourites, recently
// viewed, the Tagged tab, lead updates, reviews and replies, and reports
// that hide a review or suspend a listing after 3 reporters.
func TestEngagementRules(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	e.RunJobs("listing.coverSync")
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")

	// Favourites: tenants only; unknown listings refused; a second add keeps one.
	if r := owner.Do(http.MethodPost, "/me/favourites", map[string]string{"listingId": id}, ""); r.Status != http.StatusForbidden {
		t.Fatalf("owner favourite: %s", r.Raw)
	}
	if r := tenant.Do(http.MethodPost, "/me/favourites", map[string]string{"listingId": "not-an-id"}, ""); r.Status != http.StatusNotFound {
		t.Fatalf("unknown favourite: %s", r.Raw)
	}
	for range 2 {
		tenant.Do(http.MethodPost, "/me/favourites", map[string]string{"listingId": id}, "").Must(t, http.StatusNoContent)
	}
	favs := tenant.Do(http.MethodGet, "/me/favourites", nil, "").Must(t, http.StatusOK)
	if items := favs.Body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != id {
		t.Fatalf("favourites: %s", favs.Raw)
	}
	assertPreviewOnly(t, favs.Raw)
	if r := tenant.Do(http.MethodGet, "/me/favourites?view=ids", nil, "").Must(t, http.StatusOK); len(r.Body["ids"].([]any)) != 1 {
		t.Fatalf("favourite ids: %s", r.Raw)
	}
	tenant.Do(http.MethodDelete, "/me/favourites", map[string]string{"listingId": id}, "").Must(t, http.StatusNoContent)
	if r := tenant.Do(http.MethodGet, "/me/favourites", nil, "").Must(t, http.StatusOK); len(r.Body["items"].([]any)) != 0 {
		t.Fatalf("removed favourite still listed: %s", r.Raw)
	}
	e.Set(settings.FeatureFavourites, false)
	if r := tenant.Do(http.MethodPost, "/me/favourites", map[string]string{"listingId": id}, ""); r.Code() != "FEATURE_OFF" {
		t.Fatalf("favourites switched off: %s", r.Raw)
	}
	e.Set(settings.FeatureFavourites, true)

	// Reviews need a tenant plan, then a Tag; stars and length are checked.
	review := func(c *apptest.Client, stars int, text string) *apptest.Response {
		return c.Do(http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": stars, "text": text}, "")
	}
	if r := review(tenant, 5, "Great"); r.Code() != "PLAN_REQUIRED" {
		t.Fatalf("review without a plan: %s", r.Raw)
	}
	buy(t, e, tenant, "tenant7")
	if r := review(tenant, 5, "Great"); r.Code() != "FORBIDDEN" {
		t.Fatalf("review without a Tag: %s", r.Raw)
	}
	for _, bad := range []struct {
		stars int
		text  string
	}{{0, "ok"}, {6, "ok"}, {4, strings.Repeat("a", 501)}} {
		if r := review(tenant, bad.stars, bad.text); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("review %d stars, %d chars: %s", bad.stars, len(bad.text), r.Raw)
		}
	}
	if r := review(owner, 5, "My own place"); r.Code() != "FORBIDDEN" {
		t.Fatalf("publisher reviewing: %s", r.Raw)
	}

	// Recently viewed is recorded when a signed-in tenant opens a listing.
	tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	var recent *apptest.Response
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		recent = tenant.Do(http.MethodGet, "/me/recently-viewed", nil, "").Must(t, http.StatusOK)
		if strings.Contains(string(recent.Raw), id) {
			break
		}
	}
	if !strings.Contains(string(recent.Raw), id) {
		t.Fatalf("recently viewed: %s", recent.Raw)
	}
	if r := owner.Do(http.MethodGet, "/me/recently-viewed", nil, ""); r.Status != http.StatusForbidden {
		t.Fatalf("owner recently viewed: %s", r.Raw)
	}

	// Tag form checks, then the Tagged tab.
	verifyWhatsApp(t, e, tenant, "9123456780")
	for name, body := range map[string]map[string]any{
		"no consent":   {"shareCall": true},
		"no channel":   {"consent": true},
		"long message": {"shareCall": true, "consent": true, "message": strings.Repeat("a", 501)},
	} {
		if r := tenant.Do(http.MethodPost, "/listings/"+id+"/tag", body, apptest.Key()); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("tag %s: %s", name, r.Raw)
		}
	}
	if r := owner.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "consent": true}, apptest.Key()); r.Status != http.StatusForbidden {
		t.Fatalf("publisher tagging: %s", r.Raw)
	}
	tenant.Do(http.MethodPost, "/listings/"+id+"/tag", map[string]any{"shareCall": true, "consent": true, "message": "Sunday visit?"}, apptest.Key()).
		Must(t, http.StatusOK)
	tagged := tenant.Do(http.MethodGet, "/me/dashboard/tagged", nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(tagged.Raw), id) || !strings.Contains(string(tagged.Raw), "Sunday visit?") {
		t.Fatalf("tagged tab: %s", tagged.Raw)
	}

	// Lead updates: checked, owned by the publisher, and clearable.
	leads := owner.Do(http.MethodGet, "/me/dashboard/leads", nil, "").Must(t, http.StatusOK)
	leadID := leads.Body["items"].([]any)[0].(map[string]any)["id"].(string)
	lead := func(c *apptest.Client, lid string, body map[string]any) *apptest.Response {
		return c.Do(http.MethodPatch, "/me/leads/"+lid, body, "")
	}
	for name, body := range map[string]map[string]any{
		"unknown status": {"status": "won"},
		"bad date":       {"visitAt": "tomorrow"},
		"date as number": {"visitAt": 5},
		"long notes":     {"notes": strings.Repeat("n", 2001)},
	} {
		if r := lead(owner, leadID, body); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("lead %s: %s", name, r.Raw)
		}
	}
	other := signUp(t, e, "broker", "broker@example.com", "Ravi Sen")
	if r := lead(other, leadID, map[string]any{"status": "contacted"}); r.Status != http.StatusNotFound {
		t.Fatalf("another publisher's lead: %s", r.Raw)
	}
	if r := lead(owner, "not-an-id", map[string]any{"status": "contacted"}); r.Status != http.StatusNotFound {
		t.Fatalf("unknown lead: %s", r.Raw)
	}
	visit := e.Clock.Now().Add(48 * time.Hour).UTC().Format(time.RFC3339)
	up := lead(owner, leadID, map[string]any{"status": "contacted", "notes": "  Called on Monday ", "visitAt": visit}).Must(t, http.StatusOK)
	if up.Body["status"] != "contacted" || up.Body["visitAt"] == nil || !strings.Contains(string(up.Raw), "Called on Monday") {
		t.Fatalf("lead update: %s", up.Raw)
	}
	if r := lead(owner, leadID, map[string]any{"visitAt": nil}).Must(t, http.StatusOK); r.Body["visitAt"] != nil {
		t.Fatalf("visit not cleared: %s", r.Raw)
	}

	// A review is saved once per tenant and listing; saving again edits it.
	first := review(tenant, 3, "Decent place.").Must(t, http.StatusOK)
	edited := review(tenant, 5, "Lovely after a second visit.").Must(t, http.StatusOK)
	if first.Body["id"] != edited.Body["id"] || edited.Body["stars"].(float64) != 5 {
		t.Fatalf("review edit: %s / %s", first.Raw, edited.Raw)
	}
	rid := edited.Body["id"].(string)

	// Replies: only the listing's publisher, 1 to 500 characters.
	reply := func(c *apptest.Client, rv, text string) *apptest.Response {
		return c.Do(http.MethodPost, "/reviews/"+rv+"/reply", map[string]string{"text": text}, "")
	}
	if r := reply(other, rid, "Not mine"); r.Status != http.StatusNotFound {
		t.Fatalf("reply by another publisher: %s", r.Raw)
	}
	if r := reply(tenant, rid, "Me too"); r.Status != http.StatusNotFound {
		t.Fatalf("reply by the tenant: %s", r.Raw)
	}
	if r := reply(owner, "not-an-id", "Thanks"); r.Status != http.StatusNotFound {
		t.Fatalf("reply to an unknown review: %s", r.Raw)
	}
	for _, bad := range []string{"   ", strings.Repeat("r", 501)} {
		if r := reply(owner, rid, bad); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("reply of %d chars: %s", len(bad), r.Raw)
		}
	}
	e.Set(settings.FeatureReplies, false)
	if r := reply(owner, rid, "Thanks"); r.Code() != "FEATURE_OFF" {
		t.Fatalf("replies switched off: %s", r.Raw)
	}
	e.Set(settings.FeatureReplies, true)
	reply(owner, rid, "Thank you, Tina!").Must(t, http.StatusOK)
	mine := owner.Do(http.MethodGet, "/me/dashboard/reviews", nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(mine.Raw), "Lovely after a second visit.") || !strings.Contains(string(mine.Raw), "Thank you, Tina!") {
		t.Fatalf("publisher reviews: %s", mine.Raw)
	}

	// Reports: checked; the publisher cannot report their own listing; one
	// reporter counts once; 3 reporters hide a review.
	report := func(c *apptest.Client, target, targetID, reason, note string) *apptest.Response {
		return c.Do(http.MethodPost, "/reports", map[string]string{"target": target, "targetId": targetID, "reason": reason, "note": note}, "")
	}
	for name, r := range map[string]*apptest.Response{
		"unknown target": report(tenant, "user", id, "fake", ""),
		"unknown reason": report(tenant, "listing", id, "boring", ""),
		"long note":      report(tenant, "listing", id, "fake", strings.Repeat("x", 501)),
	} {
		if r.Code() != "VALIDATION_ERROR" {
			t.Errorf("report %s: %s", name, r.Raw)
		}
	}
	if r := report(tenant, "listing", "not-an-id", "fake", ""); r.Status != http.StatusNotFound {
		t.Fatalf("report of an unknown listing: %s", r.Raw)
	}
	if r := report(owner, "listing", id, "fake", ""); r.Status != http.StatusNotFound {
		t.Fatalf("reporting one's own listing: %s", r.Raw)
	}
	if r := report(tenant, "review", rid, "offensive", ""); r.Status != http.StatusNotFound {
		t.Fatalf("reporting one's own review: %s", r.Raw)
	}
	reporters := []*apptest.Client{
		signUp(t, e, "tenant", "r1@example.com", "Asha Roy"),
		signUp(t, e, "tenant", "r2@example.com", "Bina Das"),
		signUp(t, e, "tenant", "r3@example.com", "Chandan Pal"),
	}
	reviewStatus := func() string {
		var s string
		if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT status FROM engagement.reviews WHERE id = $1`, rid).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	report(reporters[0], "review", rid, "offensive", "Rude").Must(t, http.StatusNoContent)
	report(reporters[0], "review", rid, "offensive", "Rude again").Must(t, http.StatusNoContent)
	report(reporters[1], "review", rid, "offensive", "").Must(t, http.StatusNoContent)
	if s := reviewStatus(); s != "visible" {
		t.Fatalf("hidden after 2 reporters (one reported twice): %s", s)
	}
	report(reporters[2], "review", rid, "offensive", "").Must(t, http.StatusNoContent)
	if s := reviewStatus(); s != "hidden" {
		t.Fatalf("review after 3 reporters: %s", s)
	}

	// 3 reporters suspend a listing until a moderator decides.
	for _, c := range reporters {
		report(c, "listing", id, "rented", "Already let out").Must(t, http.StatusNoContent)
	}
	if r := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK); r.Body["status"] != "suspended" {
		t.Fatalf("listing after 3 reporters: %s", r.Raw)
	}
	if r := e.Client("/v1").Do(http.MethodGet, "/listings/"+id, nil, ""); r.Status != http.StatusNotFound {
		t.Fatalf("a suspended listing is public: %s", r.Raw)
	}

	// The tenant can always delete their review; a second delete finds none.
	tenant.Do(http.MethodDelete, "/listings/"+id+"/reviews", nil, "").Must(t, http.StatusNoContent)
	if r := tenant.Do(http.MethodDelete, "/listings/"+id+"/reviews", nil, ""); r.Status != http.StatusNotFound {
		t.Fatalf("second delete: %s", r.Raw)
	}
	if r := tenant.Do(http.MethodDelete, "/listings/not-an-id/reviews", nil, ""); r.Status != http.StatusNotFound {
		t.Fatalf("delete on an unknown listing: %s", r.Raw)
	}
}
