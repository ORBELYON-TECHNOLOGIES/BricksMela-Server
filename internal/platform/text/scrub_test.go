package text

import "testing"

// Contact details are removed however they are written (section 6.5),
// ordinary numbers stay.
func TestScrub(t *testing.T) {
	for in, want := range map[string]string{
		"Call 98765 43210 for a visit":         "Call for a visit",
		"Call 98765  43210 for a visit":        "Call for a visit",
		"Call 98765\t\t\t 43210 now":           "Call now",
		"+91-98300-12345 any time":             "any time",
		"WhatsApp (98) 765-43.210":             "WhatsApp",
		"फ़ोन ९८७६५४३२१० करें":                 "फ़ोन करें",
		"ফোন ৯৮৭৬৫৪৩২১০ করুন":                  "ফোন করুন",
		"mail asha@example.com or www.spam.in": "mail or",
		"9876 a@b.com 543210":                  "",
		"Rent 15000, deposit 30000, 2 BHK":     "Rent 15000, deposit 30000, 2 BHK",
		"950 sq ft, 3rd floor, 500 m to metro": "950 sq ft, 3rd floor, 500 m to metro",
		"Gate open 6 to 10, PIN 700091":        "Gate open 6 to 10, PIN 700091",
	} {
		if got := Scrub(in); got != want {
			t.Errorf("Scrub(%q) = %q, want %q", in, got, want)
		}
		if HasContact(Scrub(in)) {
			t.Errorf("contact left after scrubbing %q", in)
		}
	}
	if !HasContact("call 98765  43210") || HasContact("Rent 15000, deposit 30000") {
		t.Error("HasContact disagrees with Scrub")
	}
}
