package catalog

import "testing"

// StateID names each state the same way, however the directory or a
// publisher spells it; every India Post state name is one of the 36.
func TestStateID(t *testing.T) {
	for in, want := range map[string]string{
		"WEST BENGAL": "state:west-bengal", "West Bengal": "state:west-bengal", " west  bengal ": "state:west-bengal",
		"Orissa": "state:odisha", "Pondicherry": "state:puducherry", "Jammu & Kashmir": "state:jammu-and-kashmir",
		"THE DADRA AND NAGAR HAVELI AND DAMAN AND DIU": "state:dadra-and-nagar-haveli-and-daman-and-diu",
		"ANDAMAN AND NICOBAR ISLANDS":                  "state:andaman-and-nicobar-islands",
		"NA":                                           "", "": "", "Atlantis": "",
	} {
		if got := StateID(in); got != want {
			t.Errorf("StateID(%q) = %q, want %q", in, got, want)
		}
	}
	// The state names of the real India Post directory (statename column).
	for _, s := range []string{"UTTAR PRADESH", "MAHARASHTRA", "TAMIL NADU", "RAJASTHAN", "ANDHRA PRADESH", "MADHYA PRADESH",
		"KARNATAKA", "BIHAR", "ODISHA", "GUJARAT", "WEST BENGAL", "TELANGANA", "KERALA", "JHARKHAND", "CHHATTISGARH", "ASSAM",
		"PUNJAB", "HIMACHAL PRADESH", "UTTARAKHAND", "HARYANA", "JAMMU AND KASHMIR", "ARUNACHAL PRADESH", "MEGHALAYA", "MANIPUR",
		"TRIPURA", "DELHI", "MIZORAM", "NAGALAND", "GOA", "SIKKIM", "LADAKH", "ANDAMAN AND NICOBAR ISLANDS", "PUDUCHERRY",
		"CHANDIGARH", "THE DADRA AND NAGAR HAVELI AND DAMAN AND DIU", "LAKSHADWEEP"} {
		if StateID(s) == "" {
			t.Errorf("directory state %q is not known", s)
		}
	}
}

func TestStatesAndPrimeCities(t *testing.T) {
	places := append(statePlaces(),
		&Place{Kind: "city", ID: "city:a", Name: "Kolkata", State: "West Bengal", Popularity: 90},
		&Place{Kind: "city", ID: "city:b", Name: "Mumbai", State: "Maharashtra", Popularity: 100},
		&Place{Kind: "city", ID: "city:c", Name: "Agra", State: "Uttar Pradesh", Popularity: 90},
		&Place{Kind: "locality", ID: "loc:a", Name: "Salt Lake", Popularity: 1000})
	d := build(places, "v")
	states := d.States()
	if len(states) != 36 || states[0].Name != "Andaman and Nicobar Islands" || states[35].ID != "state:west-bengal" {
		t.Fatalf("states: %d, first %v", len(states), states[0])
	}
	prime := d.PrimeCities(2)
	if len(prime) != 2 || prime[0].Name != "Mumbai" || prime[1].Name != "Agra" {
		t.Fatalf("prime cities: %v %v", prime[0], prime[1])
	}
	if got := d.Suggest("west beng", "", 5); len(got) == 0 || got[0].ID != "state:west-bengal" {
		t.Fatalf("suggest a state: %v", got)
	}
	var nilDict *Dictionary
	if len(nilDict.States()) != 0 || len(nilDict.PrimeCities(3)) != 0 {
		t.Fatal("a missing dictionary lists nothing")
	}
}
