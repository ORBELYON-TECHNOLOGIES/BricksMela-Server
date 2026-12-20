package search

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
)

// Typed is what words typed or spoken into the search box mean: the places
// they name and the filters they ask for (section 21.4 B and J).
type Typed struct {
	Places []*catalog.Place `json:"items"`
	// Filters the words name ("2 bhk flat under 15k"); nil when they name none.
	Filters *Filters `json:"filters,omitempty"`
	// DidYouMean is the first place's name when the words were not found as
	// typed (a typing slip, another script or an older name).
	DidYouMean string `json:"didYouMean,omitempty"`
}

// Understand reads typed words. Words that only describe the home (its
// kind, rooms, budget, who it is for, furnishing, food) become filters and
// the rest is looked up as a place. When all the words together are a
// place's name ("Custom House", "Boys Hostel Road") they stay a place.
func Understand(d *catalog.Dictionary, words string, prefer catalog.Prefer, limit int) Typed {
	tokens := lex(words)
	if len(tokens) == 0 {
		return Typed{Places: []*catalog.Place{}}
	}
	literal := d.Match(words, prefer, limit)
	f, rest, described := describe(tokens)
	placeText := strings.Join(rest, " ")
	switch {
	case !described && len(rest) == len(tokens):
		// Only a place.
		return typedOf(literal, nil)
	case len(rest) == 0:
		// Only a description: the app searches the person's own area.
		if described {
			return typedOf(catalog.Match{}, &f)
		}
		return typedOf(literal, nil)
	}
	named := d.Match(placeText, prefer, limit)
	switch {
	case literal.Strong && literal.Class >= named.Class:
		return typedOf(literal, nil)
	case len(named.Places) == 0 && len(literal.Places) > 0:
		return typedOf(literal, nil)
	case !described:
		return typedOf(named, nil)
	}
	return typedOf(named, &f)
}

func typedOf(m catalog.Match, f *Filters) Typed {
	t := Typed{Places: m.Places, Filters: f, DidYouMean: m.Corrected}
	if t.Places == nil {
		t.Places = []*catalog.Place{}
	}
	return t
}

// lex splits typed words into lower-case words and numbers. Letters and
// digits part ("2bhk" is "2", "bhk"; "15k" is "15", "k"); a number keeps its
// decimal point ("1.5"); the rupee sign is the word "rs".
func lex(s string) []string {
	var out []string
	var b strings.Builder
	var kind rune
	flush := func() {
		if b.Len() > 0 {
			out = append(out, b.String())
			b.Reset()
		}
		kind = 0
	}
	rs := []rune(strings.ToLower(s))
	for i, r := range rs {
		k := rune(0)
		switch {
		case r >= '0' && r <= '9':
			k = '0'
		case r == '.' && kind == '0' && i+1 < len(rs) && rs[i+1] >= '0' && rs[i+1] <= '9':
			k = '0'
		case unicode.IsLetter(r) || unicode.IsMark(r) || unicode.IsDigit(r):
			k = 'a'
		case r == '₹':
			flush()
			out = append(out, "rs")
			continue
		}
		if k == 0 || (kind != 0 && k != kind) {
			flush()
		}
		if k != 0 {
			b.WriteRune(r)
			kind = k
		}
	}
	flush()
	return out
}

// phrase is words that describe a home, and what they set.
type phrase struct {
	words []string
	set   func(f *Filters)
}

func str(v string) *string { return &v }

func category(c string) func(*Filters) {
	return func(f *Filters) {
		if f.Category == nil {
			f.Category = str(c)
		}
	}
}

func gender(g string) func(*Filters) {
	return func(f *Filters) {
		if f.Gender == nil {
			f.Gender = str(g)
		}
	}
}

func furnishing(v string) func(*Filters) {
	return func(f *Filters) {
		if len(f.Furnishing) == 0 {
			f.Furnishing = []string{v}
		}
	}
}

func food(f *Filters) {
	if !slices.Contains(f.Flags, "foodIncluded") {
		f.Flags = append(f.Flags, "foodIncluded")
	}
}

// phrases, longest first within each meaning. Where two kinds of home are
// named, the first in this list is taken, as before ("PG" before "flat").
var phrases = func() []phrase {
	var out []phrase
	add := func(set func(*Filters), forms ...string) {
		for _, form := range forms {
			out = append(out, phrase{strings.Fields(form), set})
		}
	}
	add(category("pg"), "paying guest", "paying guests", "pg", "pgs")
	add(category("hostel"), "hostel", "hostels")
	add(category("roommate"), "room for rent", "single room", "room mate", "flat mate", "roommate", "roommates", "flatmate", "flatmates")
	add(category("villa"), "villa", "villas")
	add(category("house"), "independent house", "house", "houses")
	add(category("flat"), "flat", "flats", "apartment", "apartments")
	add(gender("female"), "women", "woman", "womens", "girls", "girl", "ladies", "lady", "female", "females")
	add(gender("male"), "men", "mens", "boys", "boy", "gents", "male", "males")
	add(furnishing("semiFurnished"), "semi furnished", "semifurnished")
	add(furnishing("unfurnished"), "unfurnished", "un furnished", "non furnished")
	add(furnishing("furnished"), "fully furnished", "full furnished", "furnished")
	add(food, "with food", "food included", "with meals", "food", "meals")
	return out
}()

// fillers are words that neither describe the home nor name a place.
var fillers = map[string]bool{
	"in": true, "at": true, "near": true, "for": true, "rent": true, "on": true, "a": true, "an": true, "the": true,
	"with": true, "show": true, "me": true, "find": true, "looking": true, "i": true, "want": true, "need": true,
	"nearby": true, "around": true, "to": true, "let": true, "rental": true, "available": true, "home": true,
	"homes": true, "room": true, "rooms": true, "property": true, "properties": true, "accommodation": true, "please": true,
}

var (
	budgetWords = map[string]bool{"under": true, "below": true, "within": true, "upto": true, "max": true, "maximum": true, "budget": true}
	rupeeWords  = map[string]bool{"rs": true, "inr": true, "rupees": true}
	bhkWords    = map[string]bool{"bhk": true, "bedroom": true, "bedrooms": true}
	thousands   = map[string]bool{"k": true, "thousand": true}
	lakhs       = map[string]bool{"lakh": true, "lakhs": true, "lac": true, "lacs": true, "l": true}
)

func isNumber(s string) bool { return s != "" && s[0] >= '0' && s[0] <= '9' }

// describe reads the words that describe a home into filters and returns the
// other words, without fillers. described reports that a filter was set.
func describe(tokens []string) (f Filters, rest []string, described bool) {
	used := make([]bool, len(tokens))
	at := func(i int) string {
		if i < len(tokens) && !used[i] {
			return tokens[i]
		}
		return ""
	}
	take := func(from, to int) {
		for i := from; i < to; i++ {
			used[i] = true
		}
	}
	// The budget: "under 15k", "below rs 8000", "up to 1.5 lakh", or a number
	// with its unit ("15k").
	for i := 0; i < len(tokens) && f.RentMaxPaise == nil; i++ {
		start, j := i, i
		worded := false
		switch {
		case budgetWords[at(j)]:
			j, worded = j+1, true
		case at(j) == "less" && at(j+1) == "than", at(j) == "up" && at(j+1) == "to":
			j, worded = j+2, true
		}
		if rupeeWords[at(j)] {
			j++
		}
		if !isNumber(at(j)) {
			continue
		}
		v, err := strconv.ParseFloat(at(j), 64)
		if err != nil {
			continue
		}
		j++
		unit := true
		switch {
		case thousands[at(j)]:
			v, j = v*1000, j+1
		case lakhs[at(j)]:
			v, j = v*100000, j+1
		default:
			unit = false
		}
		if !worded && !unit {
			continue // a bare number is a PIN code or part of a name
		}
		if rupeeWords[at(j)] {
			j++
		}
		if v >= 500 && v <= 1_000_000 {
			p := int64(v * 100)
			f.RentMaxPaise = &p
			described = true
		}
		take(start, j)
	}
	// Rooms: "2 bhk", "3 bedroom", "1 rk".
	for i := 0; i+1 < len(tokens) && len(f.BHK) == 0; i++ {
		n := at(i)
		if len(n) != 1 || n[0] < '1' || n[0] > '5' {
			continue
		}
		switch {
		case bhkWords[at(i+1)]:
			f.BHK, described = []string{"bhk" + n}, true
			take(i, i+2)
		case at(i+1) == "b" && at(i+2) == "h" && at(i+3) == "k":
			f.BHK, described = []string{"bhk" + n}, true
			take(i, i+4)
		case n == "1" && at(i+1) == "rk":
			f.BHK, described = []string{"rk1"}, true
			take(i, i+2)
		}
	}
	// Kind of home, who it is for, furnishing and food.
	before := f
	for _, p := range phrases {
		for i := 0; i+len(p.words) <= len(tokens); i++ {
			match := true
			for k, w := range p.words {
				if at(i+k) != w {
					match = false
					break
				}
			}
			if match {
				p.set(&f)
				take(i, i+len(p.words))
			}
		}
	}
	if f.Category != before.Category || f.Gender != before.Gender || len(f.Furnishing) > 0 || len(f.Flags) > 0 {
		described = true
	}
	for i, t := range tokens {
		if !used[i] && !fillers[t] {
			rest = append(rest, t)
		}
	}
	return f, rest, described
}

// Parse turns spoken or typed words into one place and filters (section
// 21.4 J), for voice search.
func (s *Service) Parse(words string) map[string]any {
	t := Understand(s.loc.Dict(), words, catalog.Prefer{}, 1)
	var place *catalog.Place
	if len(t.Places) > 0 {
		place = t.Places[0]
	}
	f := Filters{}
	if t.Filters != nil {
		f = *t.Filters
	}
	return map[string]any{"place": place, "filters": f}
}

// maxTypedLen is the longest text the search box sends.
const maxTypedLen = 80

// handleSuggest answers each keystroke of the search box from the in-memory
// place dictionary: no database or Redis round trip (section 22.1).
func (s *Service) handleSuggest(w http.ResponseWriter, r *http.Request) error {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if text.Len(q) > maxTypedLen {
		return apperr.Field("q", "Too long.")
	}
	if err := s.d.LimitLocal(r.Context(), "suggest", s.d.S().Int(settings.RateSuggest)); err != nil {
		return err
	}
	dict := s.loc.Dict()
	// near is the person's search area (a place ID): its places lead among equals.
	near := r.URL.Query().Get("near")
	if len(near) > 120 {
		near = ""
	}
	t := Understand(dict, q, dict.PreferOf(near), 8)
	// The same words mean the same for everyone.
	httpx.Public(w, 5*time.Minute)
	httpx.WriteJSON(w, http.StatusOK, t)
	return nil
}
