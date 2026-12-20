package catalog

import (
	"slices"
	"strings"
)

// otherNames are the older names, short forms and other spellings people
// type, with the name the India Post directory uses. Staff aliases
// (catalog.locality_aliases) add to these for curated localities; this list
// covers what must work with no curation at all: renamed cities, state
// codes and the few neighbourhoods whose postal name is not their common one.
var otherNames = map[string]string{
	// Renamed cities and their districts.
	"calcutta": "kolkata", "kalkata": "kolkata", "kolikata": "kolkata",
	"bangalore": "bengaluru", "bengalooru": "bengaluru", "blr": "bengaluru",
	"bombay": "mumbai", "bom": "mumbai",
	"madras": "chennai", "chn": "chennai",
	"gurgaon": "gurugram", "ggn": "gurugram",
	"vizag": "visakhapatanam", "visakhapatnam": "visakhapatanam", "vishakhapatnam": "visakhapatanam",
	"trivandrum": "thiruvananthapuram",
	"poona":      "pune",
	"baroda":     "vadodara",
	"mysore":     "mysuru",
	"allahabad":  "prayagraj",
	"cochin":     "ernakulam", "kochi": "ernakulam",
	"calicut": "kozhikode",
	"trichy":  "tiruchirappalli", "tiruchi": "tiruchirappalli",
	"belgaum":  "belagavi",
	"gulbarga": "kalaburagi",
	"bellary":  "ballari",
	"shimoga":  "shivamogga",
	"tumkur":   "tumakuru",
	"bijapur":  "vijayapura",
	"banaras":  "varanasi", "benaras": "varanasi", "benares": "varanasi", "kashi": "varanasi",
	"pondy": "puducherry",
	"simla": "shimla",
	"dilli": "delhi", "haidarabad": "hyderabad",
	// Neighbourhoods whose postal name differs.
	"salt lake": "bidhan nagar", "saltlake": "bidhan nagar",
	// State and union territory codes.
	"an": "andaman and nicobar islands", "ap": "andhra pradesh", "ar": "arunachal pradesh", "as": "assam",
	"br": "bihar", "cg": "chhattisgarh", "dl": "delhi", "ga": "goa", "gj": "gujarat", "hr": "haryana",
	"hp": "himachal pradesh", "jk": "jammu and kashmir", "jh": "jharkhand", "ka": "karnataka", "kl": "kerala",
	"mp": "madhya pradesh", "mh": "maharashtra", "mn": "manipur", "ml": "meghalaya", "mz": "mizoram",
	"nl": "nagaland", "od": "odisha", "pb": "punjab", "rj": "rajasthan", "sk": "sikkim", "tn": "tamil nadu",
	"ts": "telangana", "tg": "telangana", "tr": "tripura", "up": "uttar pradesh", "uk": "uttarakhand", "wb": "west bengal",
}

// nameWords is how many words the longest other name has.
var nameWords = func() int {
	for _, s := range indiaStates {
		for _, a := range s.aliases {
			if _, taken := otherNames[normalise(a)]; !taken {
				otherNames[normalise(a)] = normalise(s.name)
			}
		}
	}
	longest := 1
	for k := range otherNames {
		longest = max(longest, strings.Count(k, " ")+1)
	}
	return longest
}()

// typoNames are the other names long enough to be recognised with a typo.
var typoNames = func() []string {
	_ = nameWords // the state aliases are added first
	var out []string
	for k := range otherNames {
		if len(k) >= 6 && !strings.Contains(k, " ") {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}()

// renamed rewrites the other names in typed words to the directory's ("park
// street calcutta" is "park street kolkata"). ok is false when there are
// none. A single mistyped word ("banglore") is recognised too; near reports
// that one was.
func renamed(tokens []string) (out []string, near, ok bool) {
	// Most typed words have no other name: the rewritten list is started
	// only at the first one that has, with the words before it.
	start := func(i int) {
		if !ok {
			out = append(make([]string, 0, len(tokens)+2), tokens[:i]...)
		}
	}
	for i := 0; i < len(tokens); {
		matched := false
		for n := min(nameWords, len(tokens)-i); n >= 1; n-- {
			if to, hit := otherNames[strings.Join(tokens[i:i+n], " ")]; hit {
				start(i)
				out = append(out, strings.Fields(to)...)
				i, matched, ok = i+n, true, true
				break
			}
		}
		if matched {
			continue
		}
		if to := nearName(tokens[i]); to != "" {
			start(i)
			out = append(out, strings.Fields(to)...)
			near, ok = true, true
		} else if ok {
			out = append(out, tokens[i])
		}
		i++
	}
	return out, near, ok
}

// nearName is the directory name for a word one typing slip away from an
// other name ("banglore", "calcuta"), or "".
func nearName(w string) string {
	if len(w) < 6 {
		return ""
	}
	for _, k := range typoNames {
		if d := len(k) - len(w); d >= -1 && d <= 1 && k[0] == w[0] && oneEdit(w, k) {
			// "kolkata" is one letter from "kolkatta" and is already right.
			if to := otherNames[k]; to != w {
				return to
			}
		}
	}
	return ""
}

// oneEdit reports whether a becomes b by one inserted, removed, changed or
// swapped letter.
func oneEdit(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	i := 0
	for i < len(a) && a[i] == b[i] {
		i++
	}
	if len(a) == len(b) {
		if i == len(a) {
			return false // the same word
		}
		if a[i+1:] == b[i+1:] {
			return true // one letter changed
		}
		return i+1 < len(a) && a[i] == b[i+1] && a[i+1] == b[i] && a[i+2:] == b[i+2:] // two swapped
	}
	return a[i:] == b[i+1:] // one letter missing
}
