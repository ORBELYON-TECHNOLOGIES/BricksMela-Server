package catalog

import "testing"

func TestVersionBelow(t *testing.T) {
	for _, c := range []struct {
		v, min string
		want   bool
	}{
		{"1.2.10+34", "1.3.0", true},
		{"1.3.0", "1.3.0", false},
		{"1.3.0+99", "1.3.0+1", false}, // build numbers are ignored
		{"1.10.0", "1.9.9", false},     // numeric, not text, order
		{"1.9", "1.9.1", true},         // missing parts count as 0
		{"2", "1.99.99", false},
		{"1.2.3-beta", "1.2.4", true}, // trailing text in a part is ignored
		{"", "1.0.0", false},          // unknown client: never forced
		{"1.0.0", "", false},          // no minimum set
		{"99999999999.0", "1.0", false},
		{"x.y", "1.0", true},
	} {
		if got := versionBelow(c.v, c.min); got != c.want {
			t.Errorf("versionBelow(%q, %q) = %v, want %v", c.v, c.min, got, c.want)
		}
	}
}

func TestAreaName(t *testing.T) {
	for in, want := range map[string]string{
		"Koramangala VI Bk S.O": "Koramangala VI Bk",
		"Karunamoyee B.O":       "Karunamoyee",
		"Baroda House SO":       "Baroda House",
		"Kolkata GPO":           "Kolkata GPO", // a landmark of its own
		"Ghatal H.O":            "Ghatal",
		"Rampur E.D.S.O":        "Rampur",
		"Sundarpur EDBO":        "Sundarpur",
		"Bilbo":                 "Bilbo", // not a separate office type
		"Salt Lake Sector-1 SO": "Salt Lake Sector-1",
		"New Delhi":             "New Delhi",
		"SO":                    "SO",
	} {
		if got := areaName(in); got != want {
			t.Errorf("areaName(%q) = %q, want %q", in, got, want)
		}
	}
}
