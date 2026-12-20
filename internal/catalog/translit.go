package catalog

import "strings"

// The nine major Indian scripts share one layout in Unicode (each block
// follows ISCII), so one table of 128 positions reads them all.
const (
	indicFirst = 0x0900 // Devanagari
	indicLast  = 0x0D7F // Malayalam
	blockSize  = 0x80
)

// Positions within a block.
const (
	posAnusvara = 0x02
	posNukta    = 0x3C
	posVirama   = 0x4D
)

// indicLetters are the Latin letters for each position of a block: vowels,
// consonants (without their built-in "a") and vowel signs.
var indicLetters = [blockSize]string{
	0x01: "n", 0x02: "n", 0x03: "h",
	0x05: "a", 0x06: "a", 0x07: "i", 0x08: "i", 0x09: "u", 0x0A: "u", 0x0B: "ri",
	0x0E: "e", 0x0F: "e", 0x10: "ai", 0x12: "o", 0x13: "o", 0x14: "au",
	0x15: "k", 0x16: "kh", 0x17: "g", 0x18: "gh", 0x19: "ng",
	0x1A: "ch", 0x1B: "chh", 0x1C: "j", 0x1D: "jh", 0x1E: "n",
	0x1F: "t", 0x20: "th", 0x21: "d", 0x22: "dh", 0x23: "n",
	0x24: "t", 0x25: "th", 0x26: "d", 0x27: "dh", 0x28: "n", 0x29: "n",
	0x2A: "p", 0x2B: "ph", 0x2C: "b", 0x2D: "bh", 0x2E: "m",
	0x2F: "y", 0x30: "r", 0x31: "r", 0x32: "l", 0x33: "l", 0x34: "zh", 0x35: "v",
	0x36: "sh", 0x37: "sh", 0x38: "s", 0x39: "h",
	0x3E: "a", 0x3F: "i", 0x40: "i", 0x41: "u", 0x42: "u", 0x43: "ri",
	0x46: "e", 0x47: "e", 0x48: "ai", 0x4A: "o", 0x4B: "o", 0x4C: "au",
}

func isIndic(r rune) bool { return r >= indicFirst && r <= indicLast }

func isConsonantPos(p rune) bool { return p >= 0x15 && p <= 0x39 }

func isVowelSignPos(p rune) bool { return p >= 0x3E && p <= 0x4C }

// dropsFinalA: Hindi, Marathi, Bengali, Punjabi and Gujarati do not say the
// built-in "a" at the end of a word or between two full syllables; the
// southern scripts and Odia do.
func dropsFinalA(r rune) bool { return r < 0x0B00 }

// syllable is one consonant and its vowel.
type syllable struct {
	cons, vowel string
	builtIn     bool // the vowel is the consonant's own "a"
}

// romanise writes runs of Indian script in Latin letters, the way place
// names are usually spelt in English ("कोलकाता" is "kolkata", "ಬೆಂಗಳೂರು" is
// "bengaluru"). It is approximate: the result is matched with typo
// tolerance, never shown.
func romanise(s string) string {
	hasIndic := false
	for _, r := range s {
		if isIndic(r) {
			hasIndic = true
			break
		}
	}
	if !hasIndic {
		return s
	}
	var b strings.Builder
	rs := []rune(s)
	for i := 0; i < len(rs); {
		if !isIndic(rs[i]) {
			b.WriteRune(rs[i])
			i++
			continue
		}
		j := i
		for j < len(rs) && isIndic(rs[j]) {
			j++
		}
		b.WriteString(romaniseWord(rs[i:j]))
		i = j
	}
	return b.String()
}

func romaniseWord(rs []rune) string {
	north := dropsFinalA(rs[0])
	var syl []syllable
	for i := 0; i < len(rs); i++ {
		p := (rs[i] - indicFirst) % blockSize
		switch {
		case p >= 0x66 && p <= 0x6F: // digits
			syl = append(syl, syllable{cons: string('0' + p - 0x66)})
		case isConsonantPos(p):
			c := indicLetters[p]
			// A dot below turns d into the flapped r of "Kharagpur".
			if i+1 < len(rs) && (rs[i+1]-indicFirst)%blockSize == posNukta {
				if c == "d" || c == "dh" {
					c = "r"
				}
				i++
			}
			sy := syllable{cons: c, vowel: "a", builtIn: true}
			if i+1 < len(rs) {
				switch n := (rs[i+1] - indicFirst) % blockSize; {
				case n == posVirama:
					sy.vowel, sy.builtIn = "", false
					i++
				case isVowelSignPos(n) && indicLetters[n] != "":
					sy.vowel, sy.builtIn = indicLetters[n], false
					i++
				}
			}
			syl = append(syl, sy)
		case p == posAnusvara || p == 0x01:
			// The nasal dot is m before p, b and m, otherwise n.
			nasal := "n"
			if i+1 < len(rs) {
				if n := (rs[i+1] - indicFirst) % blockSize; n >= 0x2A && n <= 0x2E {
					nasal = "m"
				}
			}
			syl = append(syl, syllable{cons: nasal})
		case indicLetters[p] != "":
			syl = append(syl, syllable{vowel: indicLetters[p]})
		}
	}
	if north {
		// The built-in "a" is silent at the end of a word, and between a
		// syllable with a vowel and one that follows with a vowel.
		if n := len(syl); n > 1 && syl[n-1].builtIn {
			syl[n-1].vowel = ""
		}
		for i := len(syl) - 2; i >= 1; i-- {
			if syl[i].builtIn && syl[i].vowel != "" && syl[i-1].vowel != "" && syl[i+1].vowel != "" && syl[i+1].cons != "" {
				syl[i].vowel = ""
			}
		}
	}
	var b strings.Builder
	for _, sy := range syl {
		b.WriteString(sy.cons)
		b.WriteString(sy.vowel)
	}
	return b.String()
}
