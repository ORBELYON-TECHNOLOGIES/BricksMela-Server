package search

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"bricksmela/backend/internal/catalog"
)

func TestLex(t *testing.T) {
	for in, want := range map[string]string{
		"2bhk under ₹15k in Koramangala": "2 bhk under rs 15 k in koramangala",
		"up to 1.5 lakh":                 "up to 1.5 lakh",
		"  PG,for  girls!! ":             "pg for girls",
		"Sector-62 (Noida)":              "sector 62 noida",
		"flat near 560034.":              "flat near 560034",
		"कोलकाता pg":                     "कोलकाता pg",
		"":                               "",
	} {
		if got := strings.Join(lex(in), " "); got != want {
			t.Errorf("lex(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDescribe(t *testing.T) {
	for _, c := range []struct {
		in, filters, rest string
	}{
		{"2 bhk flat under 15k", "category=flat,bhk=bhk2,rentMax=1500000", ""},
		{"pg for girls with food near koramangala", "category=pg,gender=female,flags=foodIncluded", "koramangala"},
		{"fully furnished villa below rs 1.5 lakh", "category=villa,rentMax=15000000,furnishing=furnished", ""},
		{"semi furnished 3 bedroom house in salt lake", "category=house,bhk=bhk3,furnishing=semiFurnished", "salt lake"},
		{"1 rk whitefield", "bhk=rk1", "whitefield"},
		{"hostels for boys", "category=hostel,gender=male", ""},
		{"roommate in pune up to 9 thousand", "category=roommate,rentMax=900000", "pune"},
		// A bare number is a PIN code or part of a name, never a budget.
		{"560034", "", "560034"},
		{"sector 62 noida", "", "sector 62 noida"},
		// A budget no home has is not a filter.
		{"flat under 100", "category=flat", ""},
		{"flat under 99999999", "category=flat", ""},
		// The first kind of home named wins, as before.
		{"pg or flat", "category=pg", "or"},
	} {
		f, rest, described := describe(lex(c.in))
		if got := filtersOf(&f); got != c.filters {
			t.Errorf("describe(%q) filters = %q, want %q", c.in, got, c.filters)
		}
		if got := strings.Join(rest, " "); got != c.rest {
			t.Errorf("describe(%q) rest = %q, want %q", c.in, got, c.rest)
		}
		if described != (c.filters != "") {
			t.Errorf("describe(%q) described = %v", c.in, described)
		}
	}
}

// filtersOf is filterText with the flags, and "" for no filters.
func filtersOf(f *Filters) string {
	if f == nil {
		return ""
	}
	parts := strings.Split(filterText(*f), ",")
	if len(f.Flags) > 0 {
		parts = append(parts, "flags="+strings.Join(f.Flags, "+"))
	}
	return strings.Trim(strings.Join(parts, ","), ",")
}

func typedDict() *catalog.Dictionary {
	pin := func(s string) *string { return &s }
	area := func(code, slug, name, district, state string) *catalog.Place {
		return &catalog.Place{ID: "po:" + code + ":" + slug, Name: name, Kind: "area", City: district, State: state, Pincode: pin(code), Popularity: 20}
	}
	return catalog.NewDictionary([]*catalog.Place{
		{ID: "dist:karnataka:bengaluru-urban", Name: "Bengaluru Urban", Kind: "district", City: "Bengaluru Urban", State: "Karnataka"},
		{ID: "pin:560034", Name: "560034", Kind: "pincode", City: "Bengaluru Urban", State: "Karnataka", Pincode: pin("560034")},
		area("560034", "koramangala", "Koramangala", "Bengaluru Urban", "Karnataka"),
		area("560066", "whitefield", "Whitefield", "Bengaluru Urban", "Karnataka"),
		area("700001", "custom-house", "Custom House", "Kolkata", "West Bengal"),
		area("500007", "boys-hostel-road", "Boys Hostel Road", "Hyderabad", "Telangana"),
		area("411001", "pune", "Pune", "Pune", "Maharashtra"),
	})
}

func TestUnderstand(t *testing.T) {
	d := typedDict()
	for _, c := range []struct {
		name, q, first, filters, didYouMean string
	}{
		{"only a place", "koramangala", "po:560034:koramangala", "", ""},
		{"a place and a description", "2 bhk flat in koramangala under 20k", "po:560034:koramangala", "category=flat,bhk=bhk2,rentMax=2000000", ""},
		{"the description first or last", "koramangala pg for girls", "po:560034:koramangala", "category=pg,gender=female", ""},
		{"a name made of describing words stays a place", "boys hostel road", "po:500007:boys-hostel-road", "", ""},
		{"the same with one word", "custom house", "po:700001:custom-house", "", ""},
		{"only a description", "pg under 8000", "", "category=pg,rentMax=800000", ""},
		{"a PIN code and a description", "pg near 560034", "pin:560034", "category=pg", ""},
		{"a typing slip", "koramangla", "po:560034:koramangala", "", "Koramangala"},
		{"a typing slip with a description", "flat in whitefeild", "po:560066:whitefield", "category=flat", "Whitefield"},
		{"nothing known", "zzzzqqq", "", "", ""},
		{"nothing typed", "   ", "", "", ""},
	} {
		got := Understand(d, c.q, catalog.Prefer{}, 8)
		first := ""
		if len(got.Places) > 0 {
			first = got.Places[0].ID
		}
		if first != c.first || filtersOf(got.Filters) != c.filters || got.DidYouMean != c.didYouMean {
			t.Errorf("%s: %q = first %q, filters %q, did you mean %q; want %q, %q, %q", c.name, c.q, first, filtersOf(got.Filters),
				got.DidYouMean, c.first, c.filters, c.didYouMean)
		}
	}
	// The app reads a list, never null.
	b, err := json.Marshal(Understand(d, "pg under 8000", catalog.Prefer{}, 8))
	if err != nil || !strings.Contains(string(b), `"items":[]`) {
		t.Errorf("no places: %s %v", b, err)
	}
	if b, _ := json.Marshal(Understand(d, "koramangala", catalog.Prefer{}, 8)); strings.Contains(string(b), "filters") || strings.Contains(string(b), "didYouMean") {
		t.Errorf("only a place: %s", b)
	}
}

// FuzzUnderstand: whatever is typed, the search box answers without failing,
// with at most the places asked for and only filters a search accepts.
func FuzzUnderstand(f *testing.F) {
	d := typedDict()
	for _, s := range []string{
		"", "koramangala", "2bhk flat under ₹15k in koramangala", "pg near 560034", "1 rk", "under", "under 15", "up to", "less than k",
		"1 b h k", "कोलकाता में pg", "boys hostel road", "5 bhk 5 bhk 5 bhk", "9999999999999999999999 lakh", "1.5.5 lakh", "x\x00y", "😀 flat",
	} {
		f.Add(s)
	}
	categories := []string{"pg", "hostel", "roommate", "villa", "house", "flat"}
	f.Fuzz(func(t *testing.T, q string) {
		got := Understand(d, q, catalog.Prefer{}, 8)
		if got.Places == nil || len(got.Places) > 8 {
			t.Fatalf("%q: places %v", q, got.Places)
		}
		for _, p := range got.Places {
			if p == nil || p.ID == "" {
				t.Fatalf("%q: an empty place", q)
			}
		}
		if got.DidYouMean != "" && (len(got.Places) == 0 || !utf8.ValidString(got.DidYouMean)) {
			t.Fatalf("%q: did you mean %q with %d places", q, got.DidYouMean, len(got.Places))
		}
		fl := got.Filters
		if fl == nil {
			return
		}
		if !fl.active() {
			t.Fatalf("%q: filters that set nothing", q)
		}
		if fl.Category != nil && !slices.Contains(categories, *fl.Category) {
			t.Fatalf("%q: category %q", q, *fl.Category)
		}
		if fl.RentMaxPaise != nil && (*fl.RentMaxPaise < 50_000 || *fl.RentMaxPaise > 100_000_000) {
			t.Fatalf("%q: budget %d", q, *fl.RentMaxPaise)
		}
		if len(fl.BHK) > 1 || (len(fl.BHK) == 1 && !slices.Contains([]string{"rk1", "bhk1", "bhk2", "bhk3", "bhk4", "bhk5"}, fl.BHK[0])) {
			t.Fatalf("%q: rooms %v", q, fl.BHK)
		}
	})
}
