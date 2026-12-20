package app_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// TestPlacesFromIndiaPostAndStaff covers the two sources of place names
// (section 21.4 A/B): every India Post office and district is searchable from
// day one; staff-curated localities and cities rank first, replace the
// India Post entry of the same name, and re-file listings already live.
func TestPlacesFromIndiaPostAndStaff(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	for _, o := range []struct {
		pin, office, district string
		lat, lng              float64
	}{
		{"700091", "Salt Lake S.O", "North 24 Parganas", 22.5860, 88.4100},
		{"700091", "Karunamoyee B.O", "North 24 Parganas", 22.5820, 88.4150},
		{"700091", "Far Away BO", "North 24 Parganas", 22.9000, 88.9000}, // misplaced in the directory
		{"700059", "Baguiati S.O", "North 24 Parganas", 22.6110, 88.4290},
		{"700032", "Jadavpur University S.O", "Kolkata", 22.4980, 88.3710},
	} {
		if _, err := e.App.D.Pool.Exec(ctx, `INSERT INTO catalog.pincodes (pincode, office_name, district, state, location)
			VALUES ($1, $2, $3, 'West Bengal', ST_SetSRID(ST_MakePoint($4, $5), 4326)::geography)`, o.pin, o.office, o.district, o.lng, o.lat); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.App.Locations.Load(ctx); err != nil {
		t.Fatal(err)
	}
	web := e.Client("/v1")
	suggest := func(q string) []map[string]any {
		t.Helper()
		var out []map[string]any
		for _, it := range web.Do(http.MethodGet, "/locations/suggest?q="+url.QueryEscape(q), nil, "").Must(t, http.StatusOK).Body["items"].([]any) {
			out = append(out, it.(map[string]any))
		}
		return out
	}

	// Day one, India Post only: offices by name (without "S.O" / "B.O").
	k := suggest("karunamoyee")
	if len(k) == 0 || k[0]["kind"] != "area" || k[0]["name"] != "Karunamoyee" || k[0]["pincode"] != "700091" ||
		k[0]["city"] != "North 24 Parganas" || k[0]["id"] != "po:700091:karunamoyee" {
		t.Fatalf("area: %v", k)
	}
	if typo := suggest("karunamoye"); len(typo) == 0 || typo[0]["id"] != "po:700091:karunamoyee" {
		t.Fatalf("typo-tolerant area: %v", typo)
	}
	d := suggest("north 24 parganas")
	if len(d) == 0 || d[0]["kind"] != "district" || d[0]["state"] != "West Bengal" {
		t.Fatalf("district: %v", d)
	}
	districtID := d[0]["id"].(string)
	pin := suggest("700091")
	if len(pin) < 3 || pin[0]["id"] != "pin:700091" {
		t.Fatalf("a PIN code lists its areas after it: %v", pin)
	}

	// A home in 700091, published before staff curate anything.
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	var localityID, cityID *string
	read := func() {
		t.Helper()
		if err := e.App.D.Pool.QueryRow(ctx, `SELECT locality_id::text, city_id::text FROM search.listing_search WHERE listing_id = $1`, id).
			Scan(&localityID, &cityID); err != nil {
			t.Fatal(err)
		}
	}
	read()
	if localityID != nil || cityID != nil {
		t.Fatalf("filed under a place no one curated: %v %v", localityID, cityID)
	}
	found := func(params string) bool {
		t.Helper()
		got, _ := searchAll(t, web, mustQuery(t, params))
		for _, g := range got {
			if g == id {
				return true
			}
		}
		return false
	}
	for _, params := range []string{"placeId=po:700091:karunamoyee", "placeId=" + districtID, "placeId=pin:700091",
		"placeId=po:700059:baguiati&radiusKm=5"} {
		if !found(params) {
			t.Errorf("%s does not find the home", params)
		}
	}
	// Another district is exact: the home is not in Kolkata district.
	kd := suggest("kolkata")
	var kolkataDistrict string
	for _, p := range kd {
		if p["kind"] == "district" {
			kolkataDistrict = p["id"].(string)
		}
	}
	if kolkataDistrict == "" || found("placeId="+kolkataDistrict) {
		t.Fatalf("Kolkata district: %v", kd)
	}
	// A misplaced office is placed at its PIN code's centre, not 50 km away.
	if !found("placeId=po:700091:far-away&radiusKm=2") {
		t.Fatal("a misplaced office was not moved to its PIN code's centre")
	}

	// Staff curate Salt Lake, Kolkata: it ranks first, replaces the India Post
	// entry of that name, and the home already live is filed under it.
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	written(t, super.c.Do(http.MethodPost, "/content/localities", map[string]any{"name": "Salt Lake", "city": "Kolkata",
		"state": "West Bengal", "district": "North 24 Parganas", "pincodes": []string{"700091"}, "lat": 22.5867, "lng": 88.4106,
		"aliases": []map[string]string{{"alias": "Bidhannagar", "kind": "oldName"}}}, ""))
	e.RunJobs("listing.relocate")
	read()
	if localityID == nil || cityID == nil {
		t.Fatal("the live home was not filed under the new locality and city")
	}
	var centred bool
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT centre IS NOT NULL FROM catalog.cities WHERE name = 'Kolkata'`).Scan(&centred); err != nil || !centred {
		t.Fatalf("the new city has no centre: %v", err)
	}
	if err := e.App.Locations.Load(ctx); err != nil {
		t.Fatal(err)
	}
	s := suggest("salt lake")
	if len(s) == 0 || s[0]["kind"] != "locality" {
		t.Fatalf("curated locality first: %v", s)
	}
	for _, p := range s {
		if p["kind"] == "area" && strings.EqualFold(p["name"].(string), "Salt Lake") {
			t.Fatalf("the India Post duplicate is still offered: %v", s)
		}
	}
	if b := suggest("bidhannagar"); len(b) == 0 || b[0]["kind"] != "landmark" {
		t.Fatalf("alias: %v", b)
	}
	if !found("placeId="+s[0]["id"].(string)) || !found("placeId=city:"+*cityID) {
		t.Fatal("the curated locality or city does not find the home")
	}
	// Other India Post areas stay searchable next to curated places.
	if a := suggest("karunamoyee"); len(a) == 0 || a[0]["kind"] != "area" {
		t.Fatalf("areas after curation: %v", a)
	}
}

func mustQuery(t *testing.T, s string) url.Values {
	t.Helper()
	v, err := url.ParseQuery(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
