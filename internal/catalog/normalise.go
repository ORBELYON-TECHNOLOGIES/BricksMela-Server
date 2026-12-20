package catalog

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// plain is the bare form of a name: lower case, letters and digits, single
// spaces. Place IDs are made from it, so it must never change.
func plain(s string) string {
	var b strings.Builder
	space := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			space = false
		} else if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// normalise is the form names and typed text are compared in: Indian scripts
// written in Latin letters, accents removed, lower case, letters and digits
// only, a word break between letters and digits ("sec62" is "sec 62"), and
// each word in its usual spelling ("sec" is "sector", "6th" and "vi" are "6").
func normalise(s string) string { return strings.Join(words(s, true), " ") }

// typed is normalise for text still being typed: its last word may be the
// start of a longer one, so that word keeps its own spelling.
func typed(s string) []string { return words(s, false) }

// words splits s into compared words. full: every word is complete.
func words(s string, full bool) []string {
	if !isPlainASCII(s) {
		s = fold(s)
	}
	var out []string
	var b strings.Builder
	var last rune // 'a' in letters, '0' in digits, 0 between words
	flush := func() {
		if b.Len() > 0 {
			out = append(out, b.String())
			b.Reset()
		}
		last = 0
	}
	for _, r := range s {
		kind := rune(0)
		switch {
		case r >= 'a' && r <= 'z':
			kind = 'a'
		case r >= 'A' && r <= 'Z':
			r, kind = r+('a'-'A'), 'a'
		case r >= '0' && r <= '9':
			kind = '0'
		case r > unicode.MaxASCII && unicode.IsLetter(r):
			r, kind = unicode.ToLower(r), 'a'
		case r > unicode.MaxASCII && unicode.IsDigit(r):
			kind = '0'
		}
		if kind == 0 || (last != 0 && kind != last) {
			flush()
		}
		if kind != 0 {
			b.WriteRune(r)
			last = kind
		}
	}
	flush()
	// "6th" and "1st" were split into a number and its ending.
	for i := 1; i < len(out); i++ {
		if isDigits(out[i-1]) && ordinalEnding[out[i]] {
			out = append(out[:i], out[i+1:]...)
			i--
		}
	}
	for i, w := range out {
		if !full && i == len(out)-1 {
			break
		}
		out[i] = usual(w)
	}
	return out
}

var ordinalEnding = map[string]bool{"st": true, "nd": true, "rd": true, "th": true}

// usualWords are the short forms post office names and people use, with the
// word each stands for. Only forms with one meaning are listed ("st" could
// be street or saint, so it is not).
var usualWords = map[string]string{
	"sec": "sector", "sect": "sector", "rd": "road", "ngr": "nagar", "extn": "extension", "ext": "extension",
	"clny": "colony", "mkt": "market", "stn": "station", "rly": "railway", "blk": "block", "bk": "block",
	"indl": "industrial", "apts": "apartments", "apt": "apartments", "hsg": "housing", "soc": "society",
	"univ": "university", "ii": "2", "iii": "3", "iv": "4", "vi": "6", "vii": "7", "viii": "8", "ix": "9",
}

// usual is a word's usual spelling.
func usual(w string) string {
	if u, ok := usualWords[w]; ok {
		return u
	}
	return w
}

func isPlainASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// fold writes Indian scripts in Latin letters and removes accents
// ("Kolkāta" is "Kolkata").
func fold(s string) string {
	s = romanise(norm.NFC.String(s))
	var b strings.Builder
	for _, r := range norm.NFKD.String(s) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// compact is a normalised name with its spaces removed: "t nagar" and
// "tnagar", "salt lake" and "saltlake" are the same place.
func compact(norm string) string { return strings.ReplaceAll(norm, " ", "") }
