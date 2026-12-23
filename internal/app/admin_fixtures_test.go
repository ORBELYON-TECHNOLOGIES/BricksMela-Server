package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/secure"
	"bricksmela/backend/internal/platform/settings"
)

var idKey = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// TestAdminAppFixtures (MAINT-01) records what the server really answers to
// every read the admin app makes. The admin app's tests parse this file, so
// a renamed or retyped field fails one side or the other: this test fails
// when the server's answers no longer have the recorded shape, and the
// app's tests fail when the app no longer reads them.
// Refresh after a deliberate API change: BM_WRITE_FIXTURES=1 go test ./internal/app -run TestAdminAppFixtures
func TestAdminAppFixtures(t *testing.T) {
	adminFixtures := adminAppFile(t, "apps/bricksmela_admin/test/fixtures/admin_api.json")
	e := apptest.New(t)
	seedPlace(t, e)
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	staff(t, e, "mod@bricksmela.com", "Mita Bose", false, map[string][]string{"moderation": {"view", "approve"}})
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	lid := submitListing(t, e, owner, "Sunil Ghosh", "9830012345")
	// A second listing of the same home (a possible duplicate, MOD-04) with a
	// typed nearby place for staff to curate (LIST-10).
	secondOwner := signUp(t, e, "owner", "second@example.com", "Ravi Sen")
	secondContent := listingContent(e.Clock.Now().Add(48 * time.Hour))
	secondContent["nearby"] = []map[string]any{{"name": "Ganguly Sweets", "category": "market", "band": "km05to1"}}
	live := submitListingContent(t, e, secondOwner, "Ravi Sen", "9830054321", secondContent)
	// Documents asked for and sent for the first listing (PRIV-03).
	super.c.Do(http.MethodPost, "/moderation/queue/"+lid+"/decision", map[string]any{"decision": "askDocuments", "reasonCode": "documentsNeeded",
		"message": "Please send the electricity bill."}, apptest.Key()).Must(t, http.StatusNoContent)
	doc := []byte{0xFF, 0xD8, 0xFF, 0xE0, 'j', 'p', 'g'}
	up := owner.Do(http.MethodPost, "/me/listings/"+lid+"/documents/upload-url", map[string]any{"contentType": "image/jpeg", "bytes": len(doc)}, "").
		Must(t, http.StatusOK)
	e.Store.Upload(up.Body["uploadUrl"].(string), doc)
	owner.Do(http.MethodPost, "/me/listings/"+lid+"/documents/"+up.Body["documentId"].(string)+"/uploaded", nil, "").Must(t, http.StatusOK)
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	tk := tenant.Do(http.MethodPost, "/support/tickets", map[string]any{"category": "payment", "message": "I was charged twice."}, apptest.Key()).
		Must(t, http.StatusOK)
	super.c.Do(http.MethodPost, "/tickets/"+tk.Body["id"].(string)+"/messages", map[string]any{"message": "We are checking.", "resolve": false}, "").
		Must(t, http.StatusNoContent)
	written(t, super.c.Do(http.MethodPost, "/content/faq", map[string]any{"category": "payments", "question": "How do refunds work?",
		"answer": "Refunds go back to the original payment method.", "published": true}, ""))
	written(t, super.c.Do(http.MethodPost, "/promo", map[string]any{"code": "MONSOON20", "kind": "percentOff", "value": 20, "perUserLimit": 1,
		"planCodes": []string{"tenant30"}, "totp": super.totp(e)}, ""))
	written(t, super.c.Do(http.MethodPost, "/content/legal", map[string]any{"type": "terms", "title": "Terms of use", "material": true,
		"sections": []map[string]string{{"heading": "1. Use", "body": "Renting only."}}, "totp": super.totp(e)}, ""))
	written(t, super.c.Do(http.MethodPost, "/content/word-lists/blocked", map[string]any{"phrases": []string{"for sale", "resale"}}, ""))
	month := e.Clock.Now().Format("2006-01")
	written(t, super.c.Do(http.MethodPut, "/costs/"+month+"/vps", map[string]any{"amountPaise": 150000, "note": "Invoice 4411"}, ""))

	record := map[string]json.RawMessage{}
	get := func(key, path string) {
		t.Helper()
		record[key] = super.c.Do(http.MethodGet, path, nil, "").Must(t, http.StatusOK).Raw
	}
	get("GET /me", "/me")
	get("GET /dashboard", "/dashboard")
	get("GET /costs", "/costs?month="+month)
	get("GET /moderation/queue", "/moderation/queue")
	get("GET /moderation/queue/{id}", "/moderation/queue/"+lid)
	record["POST /moderation/queue/{id}/declaration-pdf"] = super.c.Do(http.MethodPost, "/moderation/queue/"+lid+"/declaration-pdf", nil, "").
		Must(t, http.StatusOK).Raw
	get("GET /users", "/users?q=")
	get("GET /tickets", "/tickets")
	get("GET /prices", "/prices")
	get("GET /promo", "/promo")
	get("GET /settings", "/settings")
	get("GET /staff", "/staff")
	get("GET /content/faq", "/content/faq")
	get("GET /content/legal", "/content/legal")
	get("GET /content/word-lists/{kind}", "/content/word-lists/blocked")
	get("GET /content/localities", "/content/localities?q=salt")
	get("GET /content/reason-codes", "/content/reason-codes")
	get("GET /content/ticket-categories", "/content/ticket-categories")
	get("GET /content/place-requests", "/content/place-requests")
	// A rejection of the only listing under a publisher plan makes a refund due.
	super.c.Do(http.MethodPost, "/moderation/queue/"+lid+"/decision", map[string]any{"decision": "reject", "reasonCode": "saleOrRera",
		"message": "Sale listings are not allowed."}, apptest.Key()).Must(t, http.StatusNoContent)
	get("GET /refunds", "/refunds")
	get("GET /audit", "/audit?q=")

	// Reports, reviews, zero-result places and scraping flags, with data.
	// The second listing (same test photo, so held for a moderator) is approved.
	super.c.Do(http.MethodPost, "/moderation/queue/"+live+"/decision", map[string]any{"decision": "approve"}, apptest.Key()).
		Must(t, http.StatusNoContent)
	written(t, super.c.Do(http.MethodPost, "/content/word-lists/abusive", map[string]any{"phrases": []string{"rubbish"}}, ""))
	buy(t, e, tenant, "tenant7")
	verifyWhatsApp(t, e, tenant, "9123456780")
	tenant.Do(http.MethodPost, "/listings/"+live+"/tag", map[string]any{"shareCall": true, "consent": true}, apptest.Key()).Must(t, http.StatusOK)
	review := tenant.Do(http.MethodPost, "/listings/"+live+"/reviews", map[string]any{"stars": 1, "text": "Rubbish service."}, "").
		Must(t, http.StatusOK).Body["id"].(string)
	secondOwner.Do(http.MethodPost, "/reviews/"+review+"/reply", map[string]string{"text": "Sorry to hear that."}, "").Must(t, http.StatusOK)
	reporter := signUp(t, e, "tenant", "reporter@example.com", "Asha Roy")
	reporter.Do(http.MethodPost, "/reports", map[string]string{"target": "listing", "targetId": live, "reason": "fake", "note": "Seen elsewhere"}, "").
		Must(t, http.StatusNoContent)
	reporter.Do(http.MethodPost, "/reports", map[string]string{"target": "review", "targetId": review, "reason": "offensive"}, "").
		Must(t, http.StatusNoContent)
	get("GET /reports", "/reports")
	get("GET /reviews", "/reviews")
	if _, err := e.App.D.Pool.Exec(context.Background(), `INSERT INTO catalog.pincodes (pincode, office_name, district, state, location)
		VALUES ('700064', 'Kankurgachi S.O', 'Kolkata', 'West Bengal', ST_SetSRID(ST_MakePoint(88.39, 22.58), 4326)::geography)`); err != nil {
		t.Fatal(err)
	}
	if err := e.App.Locations.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	reporter.Do(http.MethodGet, "/listings/search?placeId=pin:700064&category=pg", nil, "").Must(t, http.StatusOK)
	e.App.D.Recorder.Flush(context.Background())
	get("GET /search/zero-results", "/search/zero-results?days=7")
	e.Set(settings.RateScrape, 20)
	for range 21 {
		reporter.Do(http.MethodGet, "/listings/search", nil, "")
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if r := super.c.Do(http.MethodGet, "/security/flags", nil, "").Must(t, http.StatusOK); len(r.Body["items"].([]any)) > 0 {
			break
		}
	}
	get("GET /security/flags", "/security/flags")

	// Sign-in answers, with the tokens replaced (they are signed with test keys).
	c := e.Client("/admin/v1")
	ch := c.Do(http.MethodPost, "/auth/login", map[string]string{"email": "owner@bricksmela.com", "password": super.password}, "").Must(t, http.StatusOK)
	record["POST /auth/login"] = redact(t, ch.Raw, "challenge")
	tot := c.Do(http.MethodPost, "/auth/totp", map[string]string{"challenge": ch.Body["challenge"].(string),
		"code": secure.TOTP(super.secret, e.Clock.Now().Add(31e9))}, "")
	if tot.Status != http.StatusOK {
		e.Advance(31e9)
		tot = c.Do(http.MethodPost, "/auth/totp", map[string]string{"challenge": ch.Body["challenge"].(string),
			"code": secure.TOTP(super.secret, e.Clock.Now())}, "").Must(t, http.StatusOK)
	}
	record["POST /auth/totp"] = redact(t, tot.Raw, "accessToken", "refreshToken")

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
		if err := os.WriteFile(adminFixtures, append(out, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", adminFixtures)
		return
	}
	old, err := os.ReadFile(adminFixtures)
	if err != nil {
		t.Fatalf("no admin fixtures (%v); create them with BM_WRITE_FIXTURES=1", err)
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
			t.Errorf("%s changed shape; if deliberate, refresh with BM_WRITE_FIXTURES=1 and update the admin app.\nrecorded:\n%s\nnow:\n%s", key, a, b)
		}
	}
}

// redact replaces secrets with placeholders of the same type.
func redact(t *testing.T, raw []byte, fields ...string) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, f := range fields {
		if _, ok := m[f]; ok {
			m[f] = "redacted-" + f
		}
	}
	out, _ := json.Marshal(m)
	return out
}

// shape lists every field path with its JSON type, so values may change
// between runs but names and types may not.
func shape(t *testing.T, raw []byte) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			seen[path+" object"] = true
			for k, c := range x {
				if idKey.MatchString(k) {
					k = "{id}" // maps keyed by ID, such as photo flags
				}
				walk(path+"."+k, c)
			}
		case []any:
			seen[path+" array"] = true
			for _, c := range x {
				walk(path+"[]", c)
			}
		case nil:
			seen[path+" null"] = true
		default:
			seen[fmt.Sprintf("%s %T", path, x)] = true
		}
	}
	walk("", v)
	lines := make([]string, 0, len(seen))
	for l := range seen {
		lines = append(lines, l)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}
