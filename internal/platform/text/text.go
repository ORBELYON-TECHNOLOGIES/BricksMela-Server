// Package text holds the authoritative text rules: format validators,
// the contact scrubber (contact details are removed from every free-text
// field) and the signature name match. The app mirrors these for instant
// feedback (bm_api text_rules.dart); the server's word is final.
package text

import (
	"net/mail"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	emailRe   = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]{2,}$`)
	pincodeRe = regexp.MustCompile(`^[1-9][0-9]{5}$`)
	mobileRe  = regexp.MustCompile(`^[6-9][0-9]{9}$`)
	gstinRe   = regexp.MustCompile(`^[0-9]{2}[A-Z]{5}[0-9]{4}[A-Z][1-9A-Z]Z[0-9A-Z]$`)
	promoRe   = regexp.MustCompile(`^[A-Za-z0-9]{4,20}$`)
	otpRe     = regexp.MustCompile(`^[0-9]{6}$`)
)

const (
	PasswordMin = 8
	PasswordMax = 64
	EmailMax    = 254
	NameMax     = 80
)

// Email normalises and validates an email address; ok is false when invalid.
func Email(v string) (string, bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if len(v) > EmailMax || !emailRe.MatchString(v) {
		return "", false
	}
	// Only the bare address. The same mailbox written with a display name,
	// in angle brackets, with a comment or with a quoted name would be a
	// second account for one address, and a way back in for a blocked one.
	addr, err := mail.ParseAddress(v)
	if err != nil || addr.Name != "" || addr.Address != v {
		return "", false
	}
	return v, true
}

// Pincode reports a six-digit Indian PIN code that does not start with 0.
func Pincode(v string) bool { return pincodeRe.MatchString(v) }

// Mobile normalises an Indian mobile number to its 10 digits (accepting a
// +91 / 91 / 0 prefix and spaces or dashes); ok is false when invalid.
func Mobile(v string) (string, bool) {
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ' || r == '-' || r == '+' || r == '(' || r == ')':
		default:
			return "", false
		}
	}
	d := b.String()
	switch {
	case len(d) == 12 && strings.HasPrefix(d, "91"):
		d = d[2:]
	case len(d) == 11 && strings.HasPrefix(d, "0"):
		d = d[1:]
	}
	if !mobileRe.MatchString(d) {
		return "", false
	}
	return d, true
}

// GSTIN normalises and validates a GST identification number.
func GSTIN(v string) (string, bool) {
	v = strings.ToUpper(strings.TrimSpace(v))
	return v, gstinRe.MatchString(v)
}

// PromoCode normalises a promo code (not case-sensitive, section 4.4).
func PromoCode(v string) (string, bool) {
	v = strings.ToUpper(strings.TrimSpace(v))
	return v, promoRe.MatchString(v)
}

// OTP reports exactly six ASCII digits.
func OTP(v string) bool { return otpRe.MatchString(v) }

// PasswordLength reports 8 to 64 characters (AUTH-02), counted as characters.
func PasswordLength(v string) bool {
	n := utf8.RuneCountInString(v)
	return n >= PasswordMin && n <= PasswordMax
}

// FullName cleans a person's name: trimmed, inner spaces collapsed, no
// control characters, 2 to 80 characters with at least one letter.
func FullName(v string) (string, bool) {
	v = CollapseSpaces(v)
	n := utf8.RuneCountInString(v)
	if n < 2 || n > NameMax {
		return "", false
	}
	letter := false
	for _, r := range v {
		if unicode.IsControl(r) {
			return "", false
		}
		if unicode.IsLetter(r) {
			letter = true
		}
	}
	return v, letter
}

// NameMatches is the signature rule (section 6.2): the typed name equals the
// account name, ignoring capital letters and extra spaces.
func NameMatches(typed, account string) bool {
	a := strings.ToLower(CollapseSpaces(typed))
	return a != "" && a == strings.ToLower(CollapseSpaces(account))
}

// CollapseSpaces trims and turns every run of white space into one space.
func CollapseSpaces(v string) string { return strings.Join(strings.Fields(v), " ") }

// Clean removes control characters (except new lines and tabs) and trims, so
// stored free text cannot carry terminal escapes or invisible tricks.
func Clean(v string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || r == 0x200b || r == 0x202e || r == 0x202d || r == 0xfeff {
			return -1
		}
		return r
	}, v))
}

// Len is the length in characters, the unit of every text limit.
func Len(v string) int { return utf8.RuneCountInString(v) }

// Every repeat is bounded, so the time taken grows in a straight line with
// the text (Go's regexp is linear-time in any case).
var (
	scrubEmail = regexp.MustCompile(`[^\s@]{1,64}@[^\s@]{1,255}\.[^\s@]{2,}`)
	scrubLink  = regexp.MustCompile(`(?i)(https?://|www\.)\S+|\b[\w-]{1,63}\.(com|in|net|org|co|io|me)\b\S*`)
	// Ten or more digits of any script (९८७६..., ৯৮৭৬...), with up to three
	// separators between them: "98765 43210", "98765  43210", "(98) 765-43.210".
	scrubPhone = regexp.MustCompile(`(\+?[9९৯][1१১][\s\-.]{0,3})?\(?(?:\p{Nd}[\s\-.()]{0,3}){10,}`)
	scrubSpace = regexp.MustCompile(`[ \t]{2,}`)
)

// Scrub removes phone numbers, emails and links from free text
// (descriptions, reviews, replies, Tag messages, BR-21 and section 6.5).
// It repeats until nothing changes, so removing one detail can never join
// what is left into a new one.
func Scrub(v string) string {
	v = strings.TrimSpace(scrubSpace.ReplaceAllString(v, " "))
	for range 8 {
		next := scrubOnce(v)
		if next == v {
			return v
		}
		v = next
	}
	return v
}

func scrubOnce(v string) string {
	v = scrubEmail.ReplaceAllString(v, "")
	v = scrubLink.ReplaceAllString(v, "")
	v = scrubPhone.ReplaceAllString(v, "")
	return strings.TrimSpace(scrubSpace.ReplaceAllString(v, " "))
}

// HasContact reports whether Scrub would change v (used to flag listings).
func HasContact(v string) bool {
	return Scrub(v) != strings.TrimSpace(scrubSpace.ReplaceAllString(v, " "))
}

// ContainsPhrase reports the first phrase from list that appears in v as
// whole words, ignoring case and punctuation (blocked keywords, abusive words).
func ContainsPhrase(v string, list []string) (string, bool) {
	hay := " " + normaliseWords(v) + " "
	for _, p := range list {
		if n := normaliseWords(p); n != "" && strings.Contains(hay, " "+n+" ") {
			return p, true
		}
	}
	return "", false
}

func normaliseWords(v string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(v), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

// EscapeLike escapes text for a LIKE / ILIKE pattern, so it matches
// literally and never as wildcards.
func EscapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}
