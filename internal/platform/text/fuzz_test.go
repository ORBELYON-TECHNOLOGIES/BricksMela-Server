package text

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzText: every text check takes any input without failing, and keeps its
// contract: cleaned text is valid UTF-8 and stable; scrubbed free text holds
// no contact details (section 6.5); accepted formats read back the same.
func FuzzText(f *testing.F) {
	for _, s := range []string{
		"", "Call 98765 43210", "+91-98300-12345", "mail me at a@b.com", "www.spam.in", "nine eight seven six five four three two one zero",
		"९८७६५४३२१०", "a\u200bb@c.com", "Lake View \x00\xff Residency", strings.Repeat("9", 200), "WhatsApp 9 8 3 0 0 1 2 3 4 5",
		"Sumita Bhattacharya", "29ABCDE1234F1Z5", "MONSOON20", "700091",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c := Clean(s)
		if !utf8.ValidString(c) {
			t.Fatalf("Clean(%q) is not valid UTF-8", s)
		}
		if Clean(c) != c {
			t.Fatalf("Clean is not stable on %q", s)
		}
		if scrubbed := Scrub(c); HasContact(scrubbed) {
			t.Fatalf("contact details left after scrubbing %q: %q", s, scrubbed)
		}
		_ = CollapseSpaces(s)
		_ = Len(s)
		_ = EscapeLike(s)
		_, _ = ContainsPhrase(s, []string{"for sale", "resale"})
		if e, ok := Email(s); ok {
			if again, stillValid := Email(e); !stillValid || again != e {
				t.Fatalf("Email(%q) = %q does not read back", s, e)
			}
		}
		if m, ok := Mobile(s); ok && (len(m) != 10 || strings.Trim(m, "0123456789") != "") {
			t.Fatalf("Mobile(%q) = %q is not 10 digits", s, m)
		}
		if g, ok := GSTIN(s); ok && len(g) != 15 {
			t.Fatalf("GSTIN(%q) = %q", s, g)
		}
		_, _ = PromoCode(s)
		_ = Pincode(s)
		_ = OTP(s)
		_ = PasswordLength(s)
		if n, ok := FullName(s); ok && !NameMatches(n, n) {
			t.Fatalf("a name %q does not match itself", n)
		}
	})
}
