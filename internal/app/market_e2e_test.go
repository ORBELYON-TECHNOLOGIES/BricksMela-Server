package app_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
)

// seedPlace adds a city, a locality with its PIN code and an alias: the
// curated location data staff maintain.
func seedPlace(t *testing.T, e *apptest.Env) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO catalog.cities (id, name, state, centre, popularity) VALUES ('01936b2f-0000-7000-8000-00000000c001', 'Kolkata', 'West Bengal',
			ST_SetSRID(ST_MakePoint(88.3639, 22.5726), 4326)::geography, 100)`,
		`INSERT INTO catalog.localities (id, name, city_id, district, pincodes, centre, popularity, updated_at)
			VALUES ('01936b2f-0000-7000-8000-00000000a001', 'Salt Lake', '01936b2f-0000-7000-8000-00000000c001', 'North 24 Parganas',
			'{700091}', ST_SetSRID(ST_MakePoint(88.4106, 22.5867), 4326)::geography, 50, now())`,
		`INSERT INTO catalog.locality_aliases (id, locality_id, alias, kind) VALUES ('01936b2f-0000-7000-8000-00000000b001',
			'01936b2f-0000-7000-8000-00000000a001', 'Bidhannagar', 'oldName')`,
		`INSERT INTO catalog.pincodes (pincode, office_name, district, state, location) VALUES ('700091', 'Salt Lake Sector-1 S.O',
			'North 24 Parganas', 'West Bengal', ST_SetSRID(ST_MakePoint(88.4100, 22.5860), 4326)::geography)`,
	} {
		if _, err := e.App.D.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.App.Locations.Load(ctx); err != nil {
		t.Fatal(err)
	}
}

func verifyWhatsApp(t *testing.T, e *apptest.Env, c *apptest.Client, number string) {
	t.Helper()
	c.Do(http.MethodPost, "/me/verify/whatsapp", map[string]string{"number": number}, apptest.Key()).Must(t, http.StatusNoContent)
	code := e.WA.Code("91" + number)
	c.Do(http.MethodPost, "/me/verify/whatsapp/confirm", map[string]string{"number": number, "code": code}, "").Must(t, http.StatusOK)
}

// appGateways are the payment screens the current app opens.
var appGateways = []string{"cashfree", "razorpay"}

// online makes an order request as the current app sends it.
func online(body map[string]any) map[string]any {
	out := map[string]any{"channel": "online", "gateways": appGateways}
	for k, v := range body {
		out[k] = v
	}
	return out
}

var testNumbers atomic.Int64

// ensureNumber gives the user a verified WhatsApp number when they have
// none: Cashfree needs the buyer's phone.
func ensureNumber(t *testing.T, e *apptest.Env, c *apptest.Client) {
	t.Helper()
	if me := c.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK); me.Body["whatsappNumber"] != nil {
		return
	}
	verifyWhatsApp(t, e, c, fmt.Sprintf("97001%05d", testNumbers.Add(1)))
}

// payOrder pays an open order at its gateway as the buyer would and
// confirms it, returning the confirmation.
func payOrder(t *testing.T, e *apptest.Env, c *apptest.Client, o *apptest.Response) *apptest.Response {
	t.Helper()
	id := o.Body["id"].(string)
	co, _ := o.Body["checkout"].(map[string]any)
	proof := map[string]any{}
	switch o.Body["gateway"] {
	case "cashfree":
		if sub, _ := co["subscriptionRef"].(string); sub != "" {
			e.Cashfree.Authorize(sub)
		} else {
			e.Cashfree.Pay(id)
		}
	case "razorpay":
		b := o.Body["breakdown"].(map[string]any)
		total := int64(b["basePaise"].(float64) - b["discountPaise"].(float64) + b["gstPaise"].(float64))
		payID, sig := e.Pay.Pay(co["orderRef"].(string), total)
		proof = map[string]any{"paymentId": payID, "signature": sig}
	default:
		t.Fatalf("order without a gateway: %s", o.Raw)
	}
	return c.Do(http.MethodPost, "/orders/"+id+"/confirm", proof, "confirm-"+id).Must(t, http.StatusOK)
}

// buy pays for a plan through the active gateway and returns the confirmed
// order.
func buy(t *testing.T, e *apptest.Env, c *apptest.Client, plan string) map[string]any {
	t.Helper()
	ensureNumber(t, e, c)
	key := apptest.Key()
	order := online(map[string]any{"planCode": plan, "autoRenew": false, "billingPincode": "700091"})
	o := c.Do(http.MethodPost, "/orders", order, key).Must(t, http.StatusOK)
	// The same request with the same Idempotency-Key returns the same order.
	if again := c.Do(http.MethodPost, "/orders", order, key).Must(t, http.StatusOK); again.Body["id"] != o.Body["id"] {
		t.Fatal("retried order created a second order")
	}
	res := payOrder(t, e, c, o)
	if res.Body["state"] != "success" {
		t.Fatalf("order not settled: %s", res.Raw)
	}
	// Confirming again never fulfils twice.
	id := o.Body["id"].(string)
	c.Do(http.MethodPost, "/orders/"+id+"/confirm", map[string]any{}, "confirm-again-"+id).Must(t, http.StatusOK)
	return res.Body
}

func listingContent(available time.Time) map[string]any {
	return map[string]any{
		"category": "flat", "name": "Lake View Residency",
		"address": map[string]any{"fullAddress": "12 Lake Road, Block AB", "pincode": "700091", "locality": "Salt Lake",
			"city": "Kolkata", "state": "West Bengal", "landmark": "Near City Centre", "showFullAddress": true},
		"keyword": "Salt Lake", "aliases": []string{"Bidhannagar"},
		"specs":      map[string]any{"bhk": "bhk2", "areaSqft": 950},
		"furnishing": "semiFurnished", "amenities": []string{"lift", "wifi"},
		"rent": map[string]any{"rentPaise": 1800000, "depositPaise": 3600000, "electricityIncluded": false,
			"advanceRentMonths": 1, "oneTimeChargesPaise": 0},
		"rules":       map[string]any{"whoCanStay": []string{"family", "workingProfessionals"}, "pets": true},
		"gate":        map[string]any{"access24h": true},
		"terms":       map[string]any{"availableFrom": available.Format(time.RFC3339), "agreementMonths": 11, "callWindow": "10 am to 7 pm"},
		"description": "Bright two-bedroom flat. Call 98765 43210 for a visit.",
	}
}

// publishListing runs the owner's journey to a live listing and returns its ID.
func publishListing(t *testing.T, e *apptest.Env, owner *apptest.Client, ownerName string) string {
	t.Helper()
	return publishListingWith(t, e, owner, ownerName, "9830012345")
}

func publishListingWith(t *testing.T, e *apptest.Env, owner *apptest.Client, ownerName, number string) string {
	t.Helper()
	id := submitListing(t, e, owner, ownerName, number)
	// Auto-live after the wait, when nothing was flagged.
	e.Advance(61 * time.Minute)
	e.RunJobs()
	mine := owner.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusOK)
	if mine.Body["status"] != "live" {
		var flags []string
		_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT flags FROM moderation.queue WHERE listing_id = $1`, id).Scan(&flags)
		t.Fatalf("not live (flags %v): %s", flags, mine.Raw)
	}
	ent := owner.Do(http.MethodGet, "/me/subscriptions?audience=publisher", nil, "").Must(t, http.StatusOK)
	if ent.Body["entitlement"].(map[string]any)["status"] != "active" {
		t.Fatalf("plan should start with the first live listing: %s", ent.Raw)
	}
	return id
}

// submitListing takes a new listing to Pending Review: photo, verified
// number, publisher plan and the signed declaration.
func submitListing(t *testing.T, e *apptest.Env, owner *apptest.Client, ownerName, number string) string {
	t.Helper()
	return submitListingContent(t, e, owner, ownerName, number, listingContent(e.Clock.Now().Add(48*time.Hour)))
}

// submitListingContent is submitListing with the listing's content given.
func submitListingContent(t *testing.T, e *apptest.Env, owner *apptest.Client, ownerName, number string, content map[string]any) string {
	t.Helper()
	draft := owner.Do(http.MethodPost, "/me/listings", content, "").Must(t, http.StatusOK)
	id := draft.Body["id"].(string)
	if draft.Body["status"] != "draft" {
		t.Fatalf("draft: %s", draft.Raw)
	}
	// Photo: signed upload, the app's PUT, then the worker's checks.
	webp, err := os.ReadFile("../apptest/testdata/photo.webp")
	if err != nil {
		t.Fatal(err)
	}
	up := owner.Do(http.MethodPost, "/me/listings/"+id+"/photos/upload-urls",
		map[string]any{"photos": []map[string]any{{"bytes": len(webp), "contentType": "image/webp", "label": "mainRoom"}}}, "").Must(t, http.StatusOK)
	slot := up.Body["uploads"].([]any)[0].(map[string]any)
	e.Store.Upload(slot["uploadUrl"].(string), webp)
	e.Advance(10 * time.Second)
	e.RunJobs("photo.process")
	content["photos"] = []map[string]any{{"id": slot["photoId"], "label": "mainRoom", "isCover": true}}
	saved := owner.Do(http.MethodPatch, "/me/listings/"+id, content, "").Must(t, http.StatusOK)
	photos := saved.Body["content"].(map[string]any)["photos"].([]any)
	if len(photos) != 1 || photos[0].(map[string]any)["url"] == nil {
		t.Fatalf("processed photo missing: %s", saved.Raw)
	}
	// Contact details are scrubbed from the description (section 6.5).
	if d := saved.Body["content"].(map[string]any)["description"].(string); strings.Contains(d, "98765") {
		t.Fatalf("number left in description: %q", d)
	}

	decl := owner.Do(http.MethodGet, "/me/declaration", nil, "").Must(t, http.StatusOK)
	version := decl.Body["version"]
	sign := func(name string) *apptest.Response {
		return owner.Do(http.MethodPost, "/me/listings/"+id+"/declaration", map[string]any{"declarationVersion": version,
			"typedName": name, "signaturePng": apptest.PNG(), "agreed": true}, apptest.Key())
	}
	if r := sign(ownerName); r.Code() != "NUMBER_NOT_VERIFIED" {
		t.Fatalf("unverified number: %s", r.Raw)
	}
	verifyWhatsApp(t, e, owner, number)
	if r := sign(ownerName); r.Code() != "PLAN_REQUIRED" {
		t.Fatalf("no plan: %s", r.Raw)
	}
	buy(t, e, owner, "publisher7")
	ent := owner.Do(http.MethodGet, "/me/subscriptions?audience=publisher", nil, "").Must(t, http.StatusOK)
	if ent.Body["entitlement"].(map[string]any)["status"] != "waiting" {
		t.Fatalf("publisher plan should wait for the first live listing: %s", ent.Raw)
	}
	if r := sign("Somebody Else"); r.Code() != "NAME_MISMATCH" {
		t.Fatalf("name mismatch: %s", r.Raw)
	}
	sub := sign("  "+strings.ToUpper(ownerName)+" ").Must(t, http.StatusOK)
	if sub.Body["status"] != "pendingReview" {
		t.Fatalf("submit: %s", sub.Raw)
	}
	return id
}

// The free preview contains only the fields of BR-10, everywhere.
var previewKeys = map[string]bool{"id": true, "name": true, "category": true, "publisherRole": true, "city": true,
	"coverUrl": true, "coverThumbUrl": true, "coverBlurHash": true, "rentPaise": true, "rentIsFrom": true, "ratingAvg": true, "ratingCount": true,
	"lockedPhotoCount": true, "featured": true}

func assertPreviewOnly(t *testing.T, raw []byte) {
	t.Helper()
	for _, forbidden := range []string{"12 Lake Road", "700091", "Salt Lake", "3600000", "Near City Centre", "9830012345", "Bright two-bedroom"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("free preview leaks %q: %s", forbidden, raw)
		}
	}
}

func TestMarketplaceJourney(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	e.RunJobs("listing.coverSync")
	// Going live stores the distance to the city's centre for whole-city
	// searches, exactly as search would compute it.
	var stored bool
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT s.city_dist_m = ST_Distance(s.location, c.centre, false)
		FROM search.listing_search s JOIN catalog.cities c ON c.id = s.city_id WHERE s.listing_id = $1`, id).Scan(&stored); err != nil || !stored {
		t.Fatalf("stored city distance: %v %v", stored, err)
	}

	// A guest searches by locality and sees only free previews.
	guest := e.Client("/v1")
	res := guest.Do(http.MethodGet, "/listings/search?placeId=loc:01936b2f-0000-7000-8000-00000000a001&radiusKm=5", nil, "").Must(t, http.StatusOK)
	items := res.Body["items"].([]any)
	if len(items) != 1 || res.Body["total"].(float64) != 1 {
		t.Fatalf("search: %s", res.Raw)
	}
	for k := range items[0].(map[string]any) {
		if !previewKeys[k] {
			t.Fatalf("preview has extra field %q", k)
		}
	}
	card := items[0].(map[string]any)
	if card["rentPaise"].(float64) != 1800000 || card["publisherRole"] != "owner" || card["city"] != "Kolkata" {
		t.Fatalf("card: %v", card)
	}
	if u, _ := card["coverUrl"].(string); !strings.HasPrefix(u, "https://cdn.test/covers/") {
		t.Fatalf("cover not public: %v", card["coverUrl"])
	}
	assertPreviewOnly(t, res.Raw)

	// Filters run on full data: a mismatch excludes it; a match keeps it.
	for q, want := range map[string]int{
		"&bhk=bhk3":                  0,
		"&bhk=bhk2,bhk3":             1,
		"&rentMaxPaise=1500000":      0,
		"&rentMinPaise=1000000":      1,
		"&flags=petsAllowed,lift":    1,
		"&flags=smokingAllowed":      0,
		"&publishers=broker":         0,
		"&category=flat&sort=newest": 1,
		"&sort=nearest":              1,
		"&maxDepositPaise=3600000":   1,
		"&preferences=bachelorWomen": 0,
	} {
		r := guest.Do(http.MethodGet, "/listings/search?placeId=loc:01936b2f-0000-7000-8000-00000000a001"+q, nil, "").Must(t, http.StatusOK)
		if got := int(r.Body["total"].(float64)); got != want {
			t.Errorf("filter %s: got %d, want %d", q, got, want)
		}
	}
	if r := guest.Do(http.MethodGet, "/listings/search?sort=nearest", nil, ""); r.Code() != "VALIDATION_ERROR" {
		t.Errorf("distance sort without place must be refused: %s", r.Raw)
	}
	if r := guest.Do(http.MethodGet, "/listings/search?radiusKm=7", nil, ""); r.Code() != "VALIDATION_ERROR" {
		t.Errorf("unknown radius must be refused: %s", r.Raw)
	}
	// The alias finds the place too, and a PIN code goes straight to it.
	sug := guest.Do(http.MethodGet, "/locations/suggest?q=bidhan", nil, "").Must(t, http.StatusOK)
	if len(sug.Body["items"].([]any)) == 0 {
		t.Fatalf("alias suggestion: %s", sug.Raw)
	}
	pin := guest.Do(http.MethodGet, "/locations/pincodes/700091", nil, "").Must(t, http.StatusOK)
	if pin.Body["city"] != "Kolkata" || pin.Body["state"] != "West Bengal" {
		t.Fatalf("pincode: %s", pin.Raw)
	}
	count := guest.Do(http.MethodGet, "/listings/search/count?placeId=pin:700091", nil, "").Must(t, http.StatusOK)
	if count.Body["total"].(float64) != 1 {
		t.Fatalf("count: %s", count.Raw)
	}

	// Details: a guest gets the preview only.
	det := guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	if det.Body["access"] != "preview" || det.Body["listing"] != nil {
		t.Fatalf("guest details: %s", det.Raw)
	}
	assertPreviewOnly(t, det.Raw)

	// Owners and brokers have no search (BR-05).
	if r := owner.Do(http.MethodGet, "/listings/search", nil, ""); r.Status != http.StatusForbidden {
		t.Fatalf("owner search: %s", r.Raw)
	}

	// A tenant without a plan: still the preview; Show number needs a plan.
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	assertPreviewOnly(t, tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK).Raw)
	if r := tenant.Do(http.MethodPost, "/listings/"+id+"/reveal-number", nil, ""); r.Code() != "PLAN_REQUIRED" {
		t.Fatalf("reveal without plan: %s", r.Raw)
	}
	tenant.Do(http.MethodPost, "/me/favourites", map[string]string{"listingId": id}, "").Must(t, http.StatusNoContent)
	if r := tenant.Do(http.MethodGet, "/me/compare?ids="+id, nil, ""); r.Code() != "PLAN_REQUIRED" {
		t.Fatalf("compare without plan: %s", r.Raw)
	}

	// With a tenant plan everything unlocks. Paying online (Cashfree) needs
	// the buyer's WhatsApp number, so Tina verifies hers first.
	verifyWhatsApp(t, e, tenant, "9123456780")
	buy(t, e, tenant, "tenant7")
	full := tenant.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusOK)
	if full.Body["access"] != "full" {
		t.Fatalf("full: %s", full.Raw)
	}
	l := full.Body["listing"].(map[string]any)
	addr := l["content"].(map[string]any)["address"].(map[string]any)
	if addr["fullAddress"] != "12 Lake Road, Block AB" || l["publisher"].(map[string]any)["displayName"] != "Sunil G." {
		t.Fatalf("full details: %s", full.Raw)
	}
	if strings.Contains(string(full.Raw), "9830012345") {
		t.Fatal("the publisher's number appears outside Show number")
	}
	move := l["moveInCost"].(map[string]any)["items"].(map[string]any)
	if move["deposit"].(float64) != 3600000 || move["advanceRent"].(float64) != 1800000 {
		t.Fatalf("move-in: %v", move)
	}
	num := tenant.Do(http.MethodPost, "/listings/"+id+"/reveal-number", nil, "").Must(t, http.StatusOK)
	if num.Body["phone"] != "+919830012345" || num.Body["tapsLeftToday"].(float64) != 39 {
		t.Fatalf("reveal: %s", num.Raw)
	}
	tenant.Do(http.MethodGet, "/me/compare?ids="+id, nil, "").Must(t, http.StatusOK)

	// Tag: needs a verified number; idempotent; one active lead.
	tagBody := map[string]any{"shareCall": true, "shareWhatsApp": true, "message": "Can I visit on Sunday? mail me at a@b.com", "consent": true}
	key := apptest.Key()
	// A tenant who paid on Google Play may have no number yet.
	playBuyer := signUp(t, e, "tenant", "pia@example.com", "Pia Roy")
	buyOnPlay(t, e, playBuyer, "tenant7")
	if r := playBuyer.Do(http.MethodPost, "/listings/"+id+"/tag", tagBody, apptest.Key()); r.Code() != "NUMBER_NOT_VERIFIED" {
		t.Fatalf("tag without number: %s", r.Raw)
	}
	t1 := tenant.Do(http.MethodPost, "/listings/"+id+"/tag", tagBody, key).Must(t, http.StatusOK)
	t2 := tenant.Do(http.MethodPost, "/listings/"+id+"/tag", tagBody, key).Must(t, http.StatusOK)
	if t1.Body["leadId"] != t2.Body["leadId"] {
		t.Fatal("ten rapid taps must make one lead")
	}
	if r := tenant.Do(http.MethodPost, "/listings/"+id+"/tag", tagBody, apptest.Key()); r.Code() != "ALREADY_TAGGED" {
		t.Fatalf("second tag: %s", r.Raw)
	}
	if strings.Contains(t1.Body["message"].(string), "@") {
		t.Fatalf("contact left in Tag message: %v", t1.Body["message"])
	}
	leads := owner.Do(http.MethodGet, "/me/dashboard/leads", nil, "").Must(t, http.StatusOK)
	lead := leads.Body["items"].([]any)[0].(map[string]any)
	if lead["phone"] != "+919123456780" || lead["tenantName"] != "Tina P." {
		t.Fatalf("lead: %s", leads.Raw)
	}
	owner.Do(http.MethodPatch, "/me/leads/"+lead["id"].(string), map[string]any{"status": "visitScheduled",
		"visitAt": e.Clock.Now().Add(24 * time.Hour).Format(time.RFC3339)}, "").Must(t, http.StatusOK)

	// Review after the Tag; the owner replies once.
	rv := tenant.Do(http.MethodPost, "/listings/"+id+"/reviews", map[string]any{"stars": 4, "text": "Clean and bright."}, "").Must(t, http.StatusOK)
	owner.Do(http.MethodPost, "/reviews/"+rv.Body["id"].(string)+"/reply", map[string]string{"text": "Thank you!"}, "").Must(t, http.StatusOK)
	again := guest.Do(http.MethodGet, "/listings/search?placeId=loc:01936b2f-0000-7000-8000-00000000a001", nil, "").Must(t, http.StatusOK)
	if r := again.Body["items"].([]any)[0].(map[string]any); r["ratingAvg"].(float64) != 4 || r["ratingCount"].(float64) != 1 {
		t.Fatalf("rating not in search: %v", r)
	}

	// Withdrawing hides the tenant from the owner.
	tenant.Do(http.MethodDelete, "/listings/"+id+"/tag", nil, "").Must(t, http.StatusNoContent)
	if n := len(owner.Do(http.MethodGet, "/me/dashboard/leads", nil, "").Must(t, http.StatusOK).Body["items"].([]any)); n != 0 {
		t.Fatalf("withdrawn lead still shown (%d)", n)
	}

	// Another owner can neither see nor change the listing (no IDOR).
	other := signUp(t, e, "owner", "other@example.com", "Arup Sen")
	other.Do(http.MethodGet, "/me/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	other.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "pause"}, "").Must(t, http.StatusNotFound)
	other.Do(http.MethodDelete, "/me/listings/"+id, nil, "").Must(t, http.StatusNotFound)

	// Pausing takes it out of search at once (1-second freshness).
	owner.Do(http.MethodPatch, "/me/listings/"+id, map[string]any{"action": "pause"}, "").Must(t, http.StatusOK)
	gone := guest.Do(http.MethodGet, "/listings/search?placeId=loc:01936b2f-0000-7000-8000-00000000a001", nil, "").Must(t, http.StatusOK)
	if gone.Body["total"].(float64) != 0 {
		t.Fatalf("paused listing still in search: %s", gone.Raw)
	}
	guest.Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)

	// Overview and analytics count real events only.
	ov := owner.Do(http.MethodGet, "/me/dashboard/overview", nil, "").Must(t, http.StatusOK)
	if ov.Body["ratingCount"].(float64) != 1 {
		t.Fatalf("overview: %s", ov.Raw)
	}
	an := owner.Do(http.MethodGet, "/me/dashboard/analytics?days=7", nil, "").Must(t, http.StatusOK)
	var taps float64
	for _, v := range an.Body["numberTaps"].([]any) {
		taps += v.(float64)
	}
	if taps != 1 {
		b, _ := json.Marshal(an.Body)
		t.Fatalf("number taps: %s", b)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
