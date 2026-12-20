package app

import "testing"

func TestTitleWords(t *testing.T) {
	for in, want := range map[string]string{
		"KOTHIMIR B.O":                 "Kothimir B.O",
		"KUMURAM BHEEM ASIFABAD":       "Kumuram Bheem Asifabad",
		"SECTOR-II (WEST) S.O.":        "Sector-II (West) S.O.",
		"ANDAMAN AND NICOBAR ISLANDS":  "Andaman and Nicobar Islands",
		"SALT LAKE CITY CE BLOCK  S.O": "Salt Lake City Ce Block S.O",
		"RAILWAY STATION R.S.":         "Railway Station R.S.",
		"NAGPUR H.Q.":                  "Nagpur H.Q.",
		"BHAWANIPATNA RYT.":            "Bhawanipatna Ryt.",
		"PHASE III":                    "Phase III",
		"KHAN/PUR":                     "Khan/Pur",
		"BARODA HOUSE SO":              "Baroda House SO",
		"KOLKATA GPO":                  "Kolkata GPO",
	} {
		if got := titleWords(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
