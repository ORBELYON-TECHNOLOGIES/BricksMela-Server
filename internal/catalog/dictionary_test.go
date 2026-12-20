package catalog

import "testing"

func pin(s string) *string { return &s }

func testDict() *Dictionary {
	return build([]*Place{
		{ID: "city:blr", Name: "Bengaluru", Kind: "city", CityID: "blr", Popularity: 900},
		{ID: "loc:kora", Name: "Koramangala", Kind: "locality", CityID: "blr", LocalityID: "kora", Pincode: pin("560034"), Popularity: 500},
		{ID: "loc:indi", Name: "Indiranagar", Kind: "locality", CityID: "blr", Pincode: pin("560038"), Popularity: 400},
		{ID: "loc:hsr", Name: "HSR Layout", Kind: "locality", CityID: "blr", Pincode: pin("560102"), Popularity: 300},
		{ID: "loc:kor-pune", Name: "Koregaon Park", Kind: "locality", CityID: "pune", Popularity: 450},
		{ID: "pin:560034", Name: "560034", Kind: "pincode", CityID: "blr", Pincode: pin("560034")},
	}, "1")
}

func ids(ps []*Place) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	return out
}

func TestSuggest(t *testing.T) {
	d := testDict()
	cases := []struct {
		name, q, city string
		first         string
		absent        string
	}{
		{"exact", "Koramangala", "", "loc:kora", ""},
		{"prefix", "kor", "blr", "loc:kora", ""},
		{"prefix prefers own city", "kore", "pune", "loc:kor-pune", ""},
		{"word prefix", "layout", "", "loc:hsr", ""},
		{"typo", "indranagar", "", "loc:indi", ""},
		{"punctuation and case", "  HSR-layout ", "", "loc:hsr", ""},
		{"PIN code", "560034", "", "pin:560034", "loc:indi"},
	}
	for _, c := range cases {
		got := d.Suggest(c.q, c.city, 5)
		if len(got) == 0 || got[0].ID != c.first {
			t.Errorf("%s: Suggest(%q) = %v, want %s first", c.name, c.q, ids(got), c.first)
		}
		for _, p := range got {
			if c.absent != "" && p.ID == c.absent {
				t.Errorf("%s: %s should not be suggested", c.name, c.absent)
			}
		}
	}
	if got := d.Suggest("560034", "", 5); len(got) != 2 || got[1].ID != "loc:kora" {
		t.Errorf("PIN code should list its localities after it, got %v", ids(got))
	}
	if got := d.Suggest("zzzzqqq", "", 5); len(got) != 0 {
		t.Errorf("nonsense should match nothing, got %v", ids(got))
	}
	if got := d.Suggest("", "", 5); got != nil {
		t.Errorf("empty query should match nothing, got %v", ids(got))
	}
	if got := d.Suggest("a", "", 2); len(got) > 2 {
		t.Errorf("limit not kept: %v", ids(got))
	}
	// The pooled scratch counts must be clean for the next query.
	for i := 0; i < 3; i++ {
		if got := d.Suggest("kor", "blr", 5); got[0].ID != "loc:kora" {
			t.Fatalf("repeat %d: %v", i, ids(got))
		}
	}
}

func TestResolve(t *testing.T) {
	d := testDict()
	if l, ok := d.Resolve("560034", "Koramangla"); !ok || l.LocalityID != "kora" {
		t.Errorf("Resolve with a typo failed: %+v %v", l, ok)
	}
	if _, ok := d.Resolve("999999", "Koramangala"); ok {
		t.Error("an unknown PIN code must not resolve")
	}
}

func BenchmarkSuggest(b *testing.B) {
	d := testDict()
	b.ReportAllocs()
	for b.Loop() {
		d.Suggest("koram", "blr", 8)
	}
}
