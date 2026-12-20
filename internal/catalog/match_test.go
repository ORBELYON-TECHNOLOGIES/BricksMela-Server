package catalog

import (
	"slices"
	"strings"
	"testing"
)

func TestNormalise(t *testing.T) {
	for in, want := range map[string]string{
		"  HSR-Layout ":          "hsr layout",
		"Sec62 Noida":            "sector 62 noida",
		"Koramangala VI Bk":      "koramangala 6 block",
		"Koramangala 6th Block":  "koramangala 6 block",
		"M.G. Road":              "m g road",
		"Station Rd":             "station road",
		"Kolkāta":                "kolkata",
		"São Tomé":               "sao tome",
		"कोलकाता":                "kolkata",
		"मुंबई":                  "mumbai",
		"पुणे":                   "pune",
		"खड़गपुर":                "kharagpur",
		"ಬೆಂಗಳೂರು":               "bengaluru",
		"சென்னை":                 "chennai",
		"७२१२११":                 "721211",
		"St Thomas Mount":        "st thomas mount", // "st" is street or saint: left alone
		"Bandra(East)":           "bandra east",
		"":                       "",
		"!!!":                    "",
		"24 Paraganas North":     "24 paraganas north",
		"Rohini Sector7":         "rohini sector 7",
		"Dadra and Nagar Haveli": "dadra and nagar haveli",
	} {
		if got := normalise(in); got != want {
			t.Errorf("normalise(%q) = %q, want %q", in, got, want)
		}
	}
	// The word being typed keeps its spelling: "sec" may become "secunderabad".
	if got := strings.Join(typed("rohini sec"), " "); got != "rohini sec" {
		t.Errorf("typed keeps the last word: %q", got)
	}
	if got := strings.Join(typed("sec 62"), " "); got != "sector 62" {
		t.Errorf("typed spells out the earlier words: %q", got)
	}
	// Place IDs are made from the bare form, which never changes.
	if got := slug("Sec62 Noida"); got != "sec62-noida" {
		t.Errorf("slug = %q", got)
	}
}

func TestRenamed(t *testing.T) {
	for in, want := range map[string]string{
		"calcutta":             "kolkata",
		"park street calcutta": "park street kolkata",
		"salt lake sector 5":   "bidhan nagar sector 5",
		"wb":                   "west bengal",
		"orissa":               "odisha",
		"banglore":             "bengaluru", // one letter missing
		"gurgoan":              "gurugram",  // two letters swapped
	} {
		got, _, ok := renamed(strings.Fields(in))
		if !ok || strings.Join(got, " ") != want {
			t.Errorf("renamed(%q) = %q %v, want %q", in, strings.Join(got, " "), ok, want)
		}
	}
	for _, in := range []string{"kolkata", "koramangala", "poonamallee", "madhapur road"} {
		if got, _, ok := renamed(strings.Fields(in)); ok {
			t.Errorf("renamed(%q) = %q, want it left alone", in, got)
		}
	}
	if _, near, _ := renamed([]string{"calcutta"}); near {
		t.Error("an other name typed exactly is not a near match")
	}
	if _, near, _ := renamed([]string{"banglore"}); !near {
		t.Error("a mistyped other name is a near match")
	}
}

func TestOffice(t *testing.T) {
	for in, want := range map[string]struct {
		name string
		rank int
	}{
		"Koramangala VI Bk S.O":       {"Koramangala VI Bk", 20},
		"Indiranagar S.O (Bengaluru)": {"Indiranagar", 20},
		"Saket SO South Delhi":        {"Saket", 20},
		"Kot BO Dharampur":            {"Kot", 0},
		"Rohini Sector 16 Po":         {"Rohini Sector 16", 20},
		"Baner Dso (Pune)":            {"Baner", 20},
		"Andheri H.O":                 {"Andheri", 30},
		"Kolkata GPO":                 {"Kolkata GPO", 30},
		"Bengaluru G.P.O.":            {"Bengaluru G.P.O.", 30},
		"Karunamoyee B.O":             {"Karunamoyee", 0},
		"Bandra(East) S.O":            {"Bandra(East)", 20},
		"Narendra Nagar":              {"Narendra Nagar", 0},
		"Bilbo":                       {"Bilbo", 0},
	} {
		if name, rank := office(in); name != want.name || rank != want.rank {
			t.Errorf("office(%q) = %q, %d; want %q, %d", in, name, rank, want.name, want.rank)
		}
	}
	if city, ok := gpoCity("Kolkata GPO"); !ok || city != "kolkata" {
		t.Errorf("gpoCity: %q %v", city, ok)
	}
	for _, name := range []string{"Ndc Mumbai GPO", "Nodal Delivery Centre Bhopal G.P.O.", "Park Street HO"} {
		if city, ok := gpoCity(name); ok {
			t.Errorf("gpoCity(%q) = %q, want none", name, city)
		}
	}
}

// matchDict is a small directory in the shape of the real one.
func matchDict() *Dictionary {
	area := func(pin, name, district, state string, rank int, urban float64, metro string) *Place {
		return &Place{ID: "po:" + pin + ":" + slug(name), Name: name, Kind: "area", City: district, State: state, Pincode: &pin,
			Popularity: rank, urban: urban, metro: metro}
	}
	pinCode := func(pin, district, state string) *Place {
		return &Place{ID: "pin:" + pin, Name: pin, Kind: "pincode", City: district, State: state, Pincode: &pin}
	}
	district := func(name, state string, urban float64) *Place {
		return &Place{ID: "dist:" + slug(state) + ":" + slug(name), Name: name, Kind: "district", City: name, State: state, urban: urban}
	}
	places := []*Place{
		district("Kolkata", "West Bengal", 1), district("Cuttack", "Odisha", 0.3), district("Medinipur West", "West Bengal", 0.1),
		district("Bengaluru Rural", "Karnataka", 0.1), district("Bengaluru Urban", "Karnataka", 0.74),
		district("Jalore", "Rajasthan", 0.1), district("New Delhi", "Delhi", 0.9),
		pinCode("700016", "Kolkata", "West Bengal"), pinCode("700156", "24 Paraganas North", "West Bengal"),
		pinCode("721211", "Medinipur West", "West Bengal"), pinCode("721212", "Medinipur West", "West Bengal"),
		pinCode("721121", "Jhargram", "West Bengal"), pinCode("712121", "Hooghly", "West Bengal"),
		pinCode("560038", "Bengaluru Urban", "Karnataka"), pinCode("625531", "Theni", "Tamil Nadu"),
		area("700016", "Park Street", "Kolkata", "West Bengal", 30, 1, "kolkata"),
		area("760002", "Park Street", "Ganjam", "Odisha", 20, 0.2, ""),
		area("700156", "New Town", "24 Paraganas North", "West Bengal", 20, 0.7, "kolkata"),
		area("700064", "Bidhan Nagar", "24 Paraganas North", "West Bengal", 20, 0.7, "kolkata"),
		area("721211", "Barhgobinda", "Medinipur West", "West Bengal", 0, 0.05, ""),
		area("721211", "Bhuta", "Medinipur West", "West Bengal", 0, 0.05, ""),
		area("560038", "Indiranagar", "Bengaluru Urban", "Karnataka", 20, 0.9, "bengaluru"),
		area("831004", "Indranagar", "East Singhbum", "Jharkhand", 0, 0.2, ""),
		area("625531", "T.nagar", "Theni", "Tamil Nadu", 20, 0.2, ""),
		area("201309", "Sec62 Noida", "Gautam Buddha Nagar", "Uttar Pradesh", 20, 0.6, ""),
		area("486111", "Delhi", "Rewa", "Madhya Pradesh", 0, 0.1, ""),
		area("591221", "Hebbal", "Belagavi", "Karnataka", 20, 0.15, ""),
		area("583268", "Hebbal", "Koppal", "Karnataka", 0, 0.1, ""),
		area("560024", "Hebbal Kempapura", "Bengaluru Urban", "Karnataka", 20, 0.9, "bengaluru"),
	}
	return build(append(places, statePlaces()...), "1")
}

func first(m Match) string {
	if len(m.Places) == 0 {
		return ""
	}
	return m.Places[0].ID
}

func TestMatch(t *testing.T) {
	d := matchDict()
	for _, c := range []struct {
		name, q, first string
		strong         bool
		corrected      string
	}{
		{"the whole name", "park street", "po:700016:park-street", true, ""},
		{"a name and its city", "park street kolkata", "po:700016:park-street", true, ""},
		{"a name and its state", "park street odisha", "po:760002:park-street", true, ""},
		{"its postal region's city", "new town kolkata", "po:700156:new-town", true, ""},
		{"an older name", "calcutta", "dist:west-bengal:kolkata", true, "Kolkata"},
		{"an older name with a typo", "calcuta", "dist:west-bengal:kolkata", false, "Kolkata"},
		{"a short form", "blr", "dist:karnataka:bengaluru-urban", true, "Bengaluru Urban"},
		{"the urban district first", "beng", "dist:karnataka:bengaluru-urban", true, ""},
		{"a state code", "wb", "state:west-bengal", true, "West Bengal"},
		{"a common name for a postal one", "salt lake", "po:700064:bidhan-nagar", true, "Bidhan Nagar"},
		{"the same, unspaced", "saltlake", "po:700064:bidhan-nagar", true, "Bidhan Nagar"},
		{"spaced differently", "tnagar", "po:625531:t-nagar", true, ""},
		{"a short word spelt out", "sector 62 noida", "po:201309:sec62-noida", true, ""},
		{"a typo", "indiranagr", "po:560038:indiranagar", false, "Indiranagar"},
		{"another script", "कोलकाता", "dist:west-bengal:kolkata", true, ""},
		{"a state before a village of its name", "delhi", "state:delhi", true, ""},
		{"a whole PIN code", "721211", "pin:721211", true, ""},
		{"a PIN code typed with spaces", " 721 211 ", "pin:721211", true, ""},
		{"a PIN code and a word of its area", "bhuta 721211", "po:721211:bhuta", true, ""},
		{"a PIN code announced", "pin code 721211", "pin:721211", true, ""},
		{"an unknown PIN code", "999999", "", false, ""},
		{"seven digits", "7212111", "", false, ""},
		{"nonsense", "zzzzqqq", "", false, ""},
		{"only punctuation", "!!!", "", false, ""},
	} {
		m := d.Match(c.q, Prefer{}, 8)
		if got := first(m); got != c.first || m.Strong != c.strong || m.Corrected != c.corrected {
			t.Errorf("%s: Match(%q) first %q strong %v corrected %q; want %q %v %q (all: %v)", c.name, c.q, got, m.Strong, m.Corrected,
				c.first, c.strong, c.corrected, ids(m.Places))
		}
	}

	// A partly typed PIN code offers only the PIN codes that start with it,
	// in order: 721121 and 712121 look similar and are elsewhere.
	if got := ids(d.Match("72121", Prefer{}, 8).Places); !slices.Equal(got, []string{"pin:721211", "pin:721212"}) {
		t.Errorf("a partly typed PIN code: %v", got)
	}
	// A whole PIN code lists its areas after it.
	if got := ids(d.Match("721211", Prefer{}, 8).Places); len(got) != 3 || got[0] != "pin:721211" {
		t.Errorf("a PIN code and its areas: %v", got)
	}
	// With words that name none of its areas the PIN code is still offered.
	if m := d.Match("zzz 721211", Prefer{}, 8); first(m) != "pin:721211" || m.Class >= classExact {
		t.Errorf("a PIN code with other words: %v class %v", ids(m.Places), m.Class)
	}
	// The town's sub office, then the city neighbourhood whose name starts
	// with the word, then the village.
	if got := ids(d.Match("hebbal", Prefer{}, 8).Places); !slices.Equal(got, []string{"po:591221:hebbal", "po:560024:hebbal-kempapura", "po:583268:hebbal"}) {
		t.Errorf("town, city neighbourhood, village: %v", got)
	}
	// A typo match never comes before a place found as typed.
	if got := ids(d.Match("indranagar", Prefer{}, 8).Places); len(got) < 2 || got[0] != "po:831004:indranagar" || got[1] != "po:560038:indiranagar" {
		t.Errorf("as typed first, then the near one: %v", got)
	}
	// Where the person is searching leads among equals.
	if got := first(d.Match("park street", d.PreferOf("state:odisha"), 8)); got != "po:760002:park-street" {
		t.Errorf("the searched state first: %s", got)
	}
	if got := first(d.Match("hebbal", d.PreferOf("dist:karnataka:bengaluru-urban"), 8)); got != "po:591221:hebbal" {
		t.Errorf("a whole name still leads a longer one in the searched district: %s", got)
	}
	// No place is offered twice, whichever way it was found.
	seenID := map[string]bool{}
	for _, p := range d.Match("bidhan nagar salt lake", Prefer{}, 8).Places {
		if seenID[p.ID] {
			t.Errorf("%s offered twice", p.ID)
		}
		seenID[p.ID] = true
	}
	// The pooled scratch counts are clean for the next query.
	for i := range 3 {
		if got := first(d.Match("salt lake", Prefer{}, 8)); got != "po:700064:bidhan-nagar" {
			t.Fatalf("repeat %d: %s", i, got)
		}
	}
}

func TestMatchLimit(t *testing.T) {
	d := matchDict()
	for _, q := range []string{"a", "park", "7", "hebbal", "west bengal"} {
		if got := d.Match(q, Prefer{}, 2).Places; len(got) > 2 {
			t.Errorf("%q: %d places for a limit of 2", q, len(got))
		}
	}
	if m := d.Match("park", Prefer{}, 0); len(m.Places) != 0 {
		t.Error("a limit of 0 offers nothing")
	}
	var none *Dictionary
	if m := none.Match("park", Prefer{}, 8); len(m.Places) != 0 {
		t.Error("a dictionary not loaded yet offers nothing")
	}
}
