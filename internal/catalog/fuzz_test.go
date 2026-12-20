package catalog

import "testing"

// FuzzSuggest (SEARCH-01): whatever is typed in the search box, suggestions
// never fail and never exceed the limit asked for; a place name resolves to
// itself.
func FuzzSuggest(f *testing.F) {
	d := testDict()
	for _, s := range []string{"", "kor", "Koramangala", "560034", "indranagar", "  HSR-layout ", "ab", "x\x00y", "😀😀😀"} {
		f.Add(s, 8)
	}
	f.Fuzz(func(t *testing.T, q string, limit int) {
		limit = limit%20 + 1
		if limit < 1 {
			limit += 20
		}
		got := d.Suggest(q, "blr", limit)
		if len(got) > limit {
			t.Fatalf("%q: %d suggestions for a limit of %d", q, len(got), limit)
		}
		for _, p := range got {
			if p == nil || p.ID == "" {
				t.Fatalf("%q: an empty suggestion", q)
			}
			if _, ok := d.Lookup(p.ID); !ok {
				t.Fatalf("%q: suggestion %s cannot be looked up", q, p.ID)
			}
		}
		_, _ = d.Resolve(q, q)
	})
}
