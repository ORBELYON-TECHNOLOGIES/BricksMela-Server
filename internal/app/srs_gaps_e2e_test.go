package app_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/platform/settings"
)

const kolkata = "/listings/search?placeId=city:01936b2f-0000-7000-8000-00000000c001"

func brokerContent(e *apptest.Env) map[string]any {
	content := listingContent(e.Clock.Now().Add(48 * time.Hour))
	content["rent"].(map[string]any)["brokeragePaise"] = 900000
	return content
}

// TestDuplicateConfirmation covers MOD-04 and BR-34: a second listing of the
// same property is flagged by address, photo and name; a moderator confirms
// it; search then shows one card whose details say "Also listed by"; nothing
// is lost and Separate undoes it.
func TestDuplicateConfirmation(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	e.Set(settings.RateScrape, 1000)
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	viewer := staff(t, e, "view@bricksmela.com", "View Only", false, map[string][]string{"moderation": {"view"}})
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	first := publishListing(t, e, owner, "Sunil Ghosh")
	broker := signUp(t, e, "broker", "broker@example.com", "Bikash Roy")
	second := submitListingContent(t, e, broker, "Bikash Roy", "9831111111", brokerContent(e))
	e.Advance(61 * time.Minute)
	e.RunJobs()

	// Flagged, so it never went live by itself.
	flags, _ := queueFlags(t, e, second)
	for _, want := range []string{"duplicateAddress", "duplicateName", "duplicatePhotos"} {
		if !slices.Contains(flags, want) {
			t.Fatalf("flags %v lack %s", flags, want)
		}
	}
	findDup := func() map[string]any {
		t.Helper()
		c := super.c.Do(http.MethodGet, "/moderation/queue/"+second, nil, "").Must(t, http.StatusOK)
		for _, d := range c.Body["duplicates"].([]any) {
			if d := d.(map[string]any); d["id"] == first {
				return d
			}
		}
		t.Fatalf("the first listing is not offered as a duplicate: %s", c.Raw)
		return nil
	}
	d := findDup()
	if d["confirmed"] != false || d["samePublisher"] != false || d["publisherRole"] != "owner" || d["status"] != "live" {
		t.Fatalf("duplicate: %v", d)
	}
	var reasons []string
	for _, r := range d["reasons"].([]any) {
		reasons = append(reasons, r.(string))
	}
	for _, want := range []string{"address", "name", "photo"} {
		if !slices.Contains(reasons, want) {
			t.Fatalf("reasons %v lack %s", reasons, want)
		}
	}

	// Refusals: view-only staff, the listing itself, an unknown listing.
	confirm := func(c *apptest.Client, id, of string) *apptest.Response {
		return c.Do(http.MethodPost, "/moderation/listings/"+id+"/duplicate", map[string]any{"of": of}, "")
	}
	if r := confirm(viewer.c, second, first); r.Code() != "FORBIDDEN" {
		t.Fatalf("view-only confirm: %s", r.Raw)
	}
	if r := confirm(super.c, second, second); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("a listing as its own duplicate: %s", r.Raw)
	}
	if r := confirm(super.c, second, "01936b2f-0000-7000-8000-000000000999"); r.Code() != "NOT_FOUND" {
		t.Fatalf("unknown listing: %s", r.Raw)
	}
	confirm(super.c, second, first).Must(t, http.StatusNoContent)
	if d := findDup(); d["confirmed"] != true {
		t.Fatalf("not confirmed: %v", d)
	}
	super.c.Do(http.MethodPost, "/moderation/queue/"+second+"/decision", map[string]any{"decision": "approve"}, apptest.Key()).
		Must(t, http.StatusNoContent)

	// One card for the property; its details name the other publisher.
	guest := e.Client("/v1")
	res := guest.Do(http.MethodGet, kolkata, nil, "").Must(t, http.StatusOK)
	if res.Body["total"].(float64) != 1 {
		t.Fatalf("a confirmed duplicate shows twice: %s", res.Raw)
	}
	shown := res.Body["items"].([]any)[0].(map[string]any)["id"].(string)
	other := map[string]string{first: second, second: first}[shown]
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	buy(t, e, tenant, "tenant7")
	det := tenant.Do(http.MethodGet, "/listings/"+shown, nil, "").Must(t, http.StatusOK)
	also := det.Body["listing"].(map[string]any)["alsoListedBy"].([]any)
	if len(also) != 1 || also[0].(map[string]any)["id"] != other {
		t.Fatalf("also listed by: %v", also)
	}
	// Both listings, their plans and history stay; Separate shows both again.
	for _, c := range []*apptest.Client{owner, broker} {
		if n := len(c.Do(http.MethodGet, "/me/listings", nil, "").Must(t, http.StatusOK).Body["items"].([]any)); n != 1 {
			t.Fatalf("a publisher lost a listing: %d", n)
		}
	}
	super.c.Do(http.MethodPost, "/moderation/listings/"+second+"/separate", nil, "").Must(t, http.StatusNoContent)
	if n := guest.Do(http.MethodGet, kolkata, nil, "").Must(t, http.StatusOK).Body["total"].(float64); n != 2 {
		t.Fatalf("after separating: %v listings shown", n)
	}
	if r := super.c.Do(http.MethodPost, "/moderation/listings/"+second+"/separate", nil, ""); r.Code() != "CONFLICT" {
		t.Fatalf("separating twice: %s", r.Raw)
	}
	audit := super.c.Do(http.MethodGet, "/audit", nil, "").Must(t, http.StatusOK)
	for _, a := range []string{"moderation.confirmDuplicate", "moderation.separateDuplicate"} {
		if !strings.Contains(string(audit.Raw), a) {
			t.Fatalf("audit lacks %s", a)
		}
	}
}

// TestNearbyPlacesCuration covers LIST-10: a nearby place picked from the
// BricksMela place list takes its spelling; typed ones (and IDs that are
// unknown or too large to be "nearby") are queued once per name and PIN code
// for staff, counting each listing once.
func TestNearbyPlacesCuration(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	viewer := staff(t, e, "help@bricksmela.com", "Help Desk", false, map[string][]string{"users": {"view"}})
	withNearby := func(content map[string]any) map[string]any {
		content["nearby"] = []map[string]any{
			{"name": "salt lake", "placeId": "loc:01936b2f-0000-7000-8000-00000000a001", "category": "landmark", "band": "under500m"},
			{"name": "Ganguly  Sweets", "category": "market", "band": "km05to1"},
			{"name": "Old Water Tank", "placeId": "loc:01936b2f-0000-7000-8000-000000000999", "category": "landmark", "band": "km1to2"},
			{"name": "700091", "placeId": "pin:700091", "category": "other", "band": "km1to2"},
		}
		return content
	}
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	first := submitListingContent(t, e, owner, "Sunil Ghosh", "9830012345", withNearby(listingContent(e.Clock.Now().Add(48*time.Hour))))
	mine := owner.Do(http.MethodGet, "/me/listings/"+first, nil, "").Must(t, http.StatusOK)
	nearby := mine.Body["content"].(map[string]any)["nearby"].([]any)
	picked := nearby[0].(map[string]any)
	if picked["name"] != "Salt Lake" || picked["placeId"] != "loc:01936b2f-0000-7000-8000-00000000a001" {
		t.Fatalf("picked place: %v", picked)
	}
	for _, n := range nearby[1:] {
		if id, _ := n.(map[string]any)["placeId"].(string); id != "" {
			t.Fatalf("an unknown or non-nearby place kept its ID: %v", n)
		}
	}

	// A second listing types the same place: one request, two listings.
	broker := signUp(t, e, "broker", "broker@example.com", "Bikash Roy")
	submitListingContent(t, e, broker, "Bikash Roy", "9831111111", withNearby(brokerContent(e)))
	list := super.c.Do(http.MethodGet, "/content/place-requests", nil, "").Must(t, http.StatusOK)
	byName := map[string]map[string]any{}
	for _, it := range list.Body["items"].([]any) {
		it := it.(map[string]any)
		byName[it["name"].(string)] = it
	}
	if len(byName) != 3 || byName["Salt Lake"] != nil {
		t.Fatalf("requests: %s", list.Raw)
	}
	g := byName["Ganguly Sweets"]
	if g == nil || g["listings"].(float64) != 2 || g["pincode"] != "700091" || g["category"] != "market" {
		t.Fatalf("typed place: %v", g)
	}
	if r := viewer.c.Do(http.MethodGet, "/content/place-requests", nil, ""); r.Code() != "FORBIDDEN" {
		t.Fatalf("without content permission: %s", r.Raw)
	}
	if r := super.c.Do(http.MethodPost, "/content/place-requests/"+g["id"].(string), map[string]any{"status": "maybe"}, ""); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("unknown decision: %s", r.Raw)
	}
	super.c.Do(http.MethodPost, "/content/place-requests/"+g["id"].(string), map[string]any{"status": "added"}, "").Must(t, http.StatusNoContent)
	open := super.c.Do(http.MethodGet, "/content/place-requests", nil, "").Must(t, http.StatusOK)
	if strings.Contains(string(open.Raw), "Ganguly Sweets") {
		t.Fatalf("a curated place is still open: %s", open.Raw)
	}
	added := super.c.Do(http.MethodGet, "/content/place-requests?status=added", nil, "").Must(t, http.StatusOK)
	if !strings.Contains(string(added.Raw), "Ganguly Sweets") {
		t.Fatalf("added list: %s", added.Raw)
	}
}

// TestRequestedDocuments covers PRIV-03 and SEC-09: documents can be sent
// only while a moderator's request is open, go to the private bucket, are
// checked by their content, are seen by moderators through short-lived
// links, and are deleted 30 days after the decision.
func TestRequestedDocuments(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	super := staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	e.Set(settings.GoLiveMode, "manual")
	broker := signUp(t, e, "broker", "broker@example.com", "Bikash Roy")
	verifyWhatsApp(t, e, broker, "9831111111")
	buy(t, e, broker, "publisher7")
	id := publishManual(t, e, broker, "Bikash Roy")
	jpeg := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, []byte(strings.Repeat("x", 2000))...)
	ask := func(contentType string, size int) *apptest.Response {
		return broker.Do(http.MethodPost, "/me/listings/"+id+"/documents/upload-url", map[string]any{"contentType": contentType, "bytes": size}, "")
	}
	if r := ask("image/jpeg", len(jpeg)); r.Code() != "CONFLICT" {
		t.Fatalf("documents before any request: %s", r.Raw)
	}
	super.c.Do(http.MethodPost, "/moderation/queue/"+id+"/decision", map[string]any{"decision": "askDocuments", "reasonCode": "documentsNeeded",
		"message": "Please send the electricity bill."}, apptest.Key()).Must(t, http.StatusNoContent)
	e.RunJobs()
	if v := broker.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK); v.Body["documentsRequested"] != true ||
		v.Body["documentsNote"] != "Supporting documents needed. Please send the electricity bill" {
		t.Fatalf("the app is not told documents were requested: %s", v.Raw)
	}
	if e.Mail.Count("Documents requested") != 1 {
		t.Fatal("no request email")
	}
	if r := ask("text/plain", 10); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("text file: %s", r.Raw)
	}
	if r := ask("application/pdf", 6<<20); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("6 MB file: %s", r.Raw)
	}
	// Another user cannot use this listing.
	other := signUp(t, e, "owner", "other@example.com", "Asha Sen")
	if r := other.Do(http.MethodPost, "/me/listings/"+id+"/documents/upload-url", map[string]any{"contentType": "image/jpeg", "bytes": 10}, ""); r.Status != http.StatusNotFound {
		t.Fatalf("another user's listing: %s", r.Raw)
	}

	// A real JPEG: stored privately, then visible to the moderator.
	up := ask("image/jpeg", len(jpeg)).Must(t, http.StatusOK)
	docID, url := up.Body["documentId"].(string), up.Body["uploadUrl"].(string)
	if !strings.HasPrefix(url, "https://r2.test/private/documents/"+id+"/") {
		t.Fatalf("not the private bucket: %s", url)
	}
	done := func(doc string) *apptest.Response {
		return broker.Do(http.MethodPost, "/me/listings/"+id+"/documents/"+doc+"/uploaded", nil, "")
	}
	if r := done(docID); r.Code() != "CONFLICT" {
		t.Fatalf("confirmed before the upload: %s", r.Raw)
	}
	e.Store.Upload(url, jpeg)
	if r := other.Do(http.MethodPost, "/me/listings/"+id+"/documents/"+docID+"/uploaded", nil, ""); r.Status != http.StatusNotFound {
		t.Fatalf("another user confirming: %s", r.Raw)
	}
	done(docID).Must(t, http.StatusOK)

	// Bytes that are not what was announced are refused and removed.
	bad := ask("image/png", len(jpeg)).Must(t, http.StatusOK)
	e.Store.Upload(bad.Body["uploadUrl"].(string), jpeg)
	if r := done(bad.Body["documentId"].(string)); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("a JPEG sent as PNG: %s", r.Raw)
	}
	key := strings.TrimSuffix(strings.TrimPrefix(bad.Body["uploadUrl"].(string), "https://r2.test/private/"), "?signed=put")
	if e.Store.Has("private", key) {
		t.Fatal("a refused file was kept")
	}
	mineDocs := broker.Do(http.MethodGet, "/me/listings/"+id+"/documents", nil, "").Must(t, http.StatusOK)
	if n := len(mineDocs.Body["items"].([]any)); n != 1 {
		t.Fatalf("publisher sees %d documents, want 1", n)
	}
	c := super.c.Do(http.MethodGet, "/moderation/queue/"+id, nil, "").Must(t, http.StatusOK)
	docs := c.Body["documents"].([]any)
	if len(docs) != 1 || !strings.HasSuffix(docs[0].(map[string]any)["url"].(string), "?signed=get") {
		t.Fatalf("moderator documents: %v", docs)
	}

	// The decision starts the 30 days; then file and record are gone.
	super.c.Do(http.MethodPost, "/moderation/queue/"+id+"/decision", map[string]any{"decision": "approve"}, apptest.Key()).
		Must(t, http.StatusNoContent)
	if r := ask("image/jpeg", 10); r.Code() != "CONFLICT" {
		t.Fatalf("documents after the decision: %s", r.Raw)
	}
	if v := broker.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK); v.Body["documentsRequested"] != false {
		t.Fatalf("still asking for documents after the decision: %s", v.Raw)
	}
	okKey := strings.TrimSuffix(strings.TrimPrefix(url, "https://r2.test/private/"), "?signed=put")
	e.Advance(29 * 24 * time.Hour)
	e.Periodic(listing.RetentionArgs{})
	if !e.Store.Has("private", okKey) {
		t.Fatal("document deleted before 30 days")
	}
	e.Advance(2 * 24 * time.Hour)
	e.Periodic(listing.RetentionArgs{})
	var n int
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM moderation.documents WHERE listing_id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 || e.Store.Has("private", okKey) {
		t.Fatalf("31 days after the decision: %d records, file kept %v", n, e.Store.Has("private", okKey))
	}
}

// TestListingSitemap covers WEB-02: the website's sitemap lists exactly the
// Live listings (IDs and last change only), cacheable at the edge; a listing
// that leaves Live drops out.
func TestListingSitemap(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	guest := e.Client("/v1")
	idx := guest.Do(http.MethodGet, "/public/sitemap", nil, "").Must(t, http.StatusOK)
	if idx.Body["total"].(float64) != 1 || idx.Body["pages"].(float64) != 1 || idx.Body["pageSize"].(float64) != 45000 {
		t.Fatalf("index: %s", idx.Raw)
	}
	if cc := idx.Header.Get("Cache-Control"); !strings.Contains(cc, "public") {
		t.Fatalf("index cache: %q", cc)
	}
	page := guest.Do(http.MethodGet, "/public/sitemap/1", nil, "").Must(t, http.StatusOK)
	items := page.Body["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != id {
		t.Fatalf("page: %s", page.Raw)
	}
	for k := range items[0].(map[string]any) {
		if k != "id" && k != "updatedAt" {
			t.Fatalf("sitemap carries %q", k)
		}
	}
	for _, p := range []string{"2", "0", "abc", "100000"} {
		if r := guest.Do(http.MethodGet, "/public/sitemap/"+p, nil, ""); r.Status != http.StatusNotFound {
			t.Fatalf("page %s: %d", p, r.Status)
		}
	}
	owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "pause"}, "").Must(t, http.StatusOK)
	if n := len(guest.Do(http.MethodGet, "/public/sitemap/1", nil, "").Must(t, http.StatusOK).Body["items"].([]any)); n != 0 {
		t.Fatalf("a paused listing is still in the sitemap (%d)", n)
	}
}
