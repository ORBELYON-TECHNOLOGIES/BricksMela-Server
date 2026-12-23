package catalog

import (
	"math"
	"slices"
	"sort"
	"strings"
)

// Match is the answer to typed place text.
type Match struct {
	Places []*Place
	// Corrected is the first place's name when the words were not found as
	// typed (a typing slip, another script or an older name), for "Showing
	// results for <name>". Empty when they were.
	Corrected string
	// Strong: the first place matches the words themselves or a known other
	// name of it, not only by typo tolerance.
	Strong bool
	// Class is how well the first place's name matches: 3 for the whole
	// name, down to the share of letters in common for a typo match.
	Class float64
}

// Prefer is where the person is searching: its places come first among equals.
type Prefer struct {
	CityID string
	// District and State are normalised names.
	District, State string
}

// PreferOf is the preference for a search area's place ID, or for a curated
// city's own ID (the older form).
func (d *Dictionary) PreferOf(id string) Prefer {
	if d == nil || id == "" {
		return Prefer{}
	}
	p, ok := d.byID[id]
	if !ok {
		return Prefer{CityID: id}
	}
	switch p.Kind {
	case "state":
		return Prefer{State: normalise(p.State)}
	case "district":
		return Prefer{District: normalise(p.Name), State: normalise(p.State)}
	}
	return Prefer{CityID: p.CityID, District: normalise(p.City), State: normalise(p.State)}
}

// Match classes, best first. Each place gets the best class its name earns,
// then small fixed adjustments for its kind and where it is: see score.
const (
	classExact       = 3.0 // the whole name
	classSquashed    = 2.9 // the whole name, spaced differently ("tnagar")
	classNameInTown  = 2.8 // the whole name and its town ("park street kolkata")
	classPrefix      = 2.5 // the start of the name
	classSquashedPre = 2.4
	classPrefixTown  = 2.3
	classWords       = 2.0 // every word starts a word of the name
	classWordsTown   = 1.9
	classStrong      = 1.9 // this and above: found as typed
	// Below 1: the share of three-letter runs in common (typo tolerance),
	// 0.3 or more; 0.45 or more when better matches already lead.
	minSimilarity     = 0.3
	minSimilarityFill = 0.45
	// A name reached through a mistyped other name ("banglore") ranks with
	// typo matches, never above what was typed.
	classNearName = 0.95
)

// maxAreaScan bounds the India Post areas one query may look at by word start.
const maxAreaScan = 12000

// Suggest ranks places for typed text; see Match.
func (d *Dictionary) Suggest(query, preferCityID string, limit int) []*Place {
	return d.Match(query, Prefer{CityID: preferCityID}, limit).Places
}

// Match ranks places for typed text.
//
// Digits only are a PIN code: six digits are that PIN code and its areas (or
// nothing, if India Post has no such code); fewer are the PIN codes that
// start with them, never codes that merely look similar. A PIN code typed
// with words names the areas of that PIN code the words match.
//
// Words are matched against every place name: the whole name, its start,
// each word's start, then with typo tolerance. Older names and short forms
// ("calcutta", "blr", "wb") are read as the directory's name. A word may
// also name the place's district or state ("anna nagar chennai"). Curated
// places, districts and states are searched in full; the 1.6 lakh India
// Post areas by word start from the third letter and with typos from the
// fifth while places are still wanted.
func (d *Dictionary) Match(query string, prefer Prefer, limit int) Match {
	if d == nil || limit <= 0 || len(d.places) == 0 {
		return Match{}
	}
	tokens := typed(query)
	if len(tokens) == 0 {
		return Match{}
	}
	if joined := strings.Join(tokens, ""); isDigits(joined) {
		return d.matchPin(joined, limit)
	}
	if pin, rest := pinAndWords(tokens); pin != "" {
		if m, ok := d.matchInPin(pin, rest, limit); ok {
			return m
		}
		tokens = rest // no such PIN code: the words alone
		if len(tokens) == 0 {
			return Match{}
		}
	}
	m := &matcher{d: d, prefer: prefer, limit: limit}
	m.c = d.scratch.Get().(*counter)
	if cap(m.c.top) < limit+1 {
		m.c.top = make([]scored, 0, limit+1)
	}
	m.top = m.c.top[:0]
	defer func() {
		m.reset()
		// The places are copied out below; the list's memory is kept.
		clear(m.top)
		m.c.top = m.top[:0]
		d.scratch.Put(m.c)
	}()
	m.run(tokens, 0)
	// The same words with older names and short forms read as the directory's.
	full := tokens
	if last := tokens[len(tokens)-1]; usual(last) != last {
		full = slices.Clone(tokens)
		full[len(full)-1] = usual(last)
	}
	if alt, near, ok := renamed(full); ok {
		limitClass := 0.0
		if near {
			limitClass = classNearName
		}
		m.reset()
		m.viaName = true
		m.run(alt, limitClass)
	}
	out := Match{Places: make([]*Place, len(m.top))}
	for k, h := range m.top {
		out.Places[k] = h.p
	}
	if len(m.top) > 0 {
		first := m.top[0]
		out.Strong = first.class >= classStrong
		out.Class = first.class
		if first.class < classStrong || first.viaName {
			out.Corrected = first.p.Name
		}
	}
	return out
}

// matchPin answers digits: a whole PIN code or the start of one.
func (d *Dictionary) matchPin(digits string, limit int) Match {
	switch {
	case len(digits) == 6:
		var out []*Place
		if p, ok := d.byID["pin:"+digits]; ok {
			out = append(out, p)
		}
		for _, p := range d.byPin[digits] {
			if p.Kind != "pincode" {
				out = append(out, p)
			}
		}
		return pinMatch(capPlaces(out, limit))
	case len(digits) < 6:
		// The PIN codes that start with these digits, in order. A code that
		// only looks similar is somewhere else entirely and is never offered.
		var out []*Place
		for k := sort.SearchStrings(d.pins, digits); k < len(d.pins) && len(out) < limit && strings.HasPrefix(d.pins[k], digits); k++ {
			out = append(out, d.byID["pin:"+d.pins[k]])
		}
		return pinMatch(out)
	}
	return Match{} // more than six digits is not a PIN code
}

// pinWords are words that only announce a PIN code.
var pinWords = map[string]bool{"pin": true, "pincode": true, "code": true, "zip": true, "postal": true}

// pinAndWords splits typed words into a six-digit PIN code and the rest.
func pinAndWords(tokens []string) (pin string, rest []string) {
	for _, t := range tokens {
		if pin == "" && len(t) == 6 && isDigits(t) {
			pin = t
		}
	}
	if pin == "" {
		return "", tokens
	}
	for _, t := range tokens {
		if t != pin && !pinWords[t] {
			rest = append(rest, t)
		}
	}
	return pin, rest
}

// matchInPin answers a PIN code typed with words: the areas of that PIN
// code the words match, best first, then the PIN code itself. ok is false
// when India Post has no such PIN code.
func (d *Dictionary) matchInPin(pin string, words []string, limit int) (Match, bool) {
	pinPlace, known := d.byID["pin:"+pin]
	if !known {
		return Match{}, false
	}
	if len(words) == 0 {
		return d.matchPin(pin, limit), true
	}
	q := newTypedQuery(words, nil)
	var hits []scored
	for _, p := range d.byPin[pin] {
		if p.Kind == "pincode" {
			continue
		}
		class := q.class(p)
		if class == 0 {
			if sim := jaccard(q.tri, p.tri); sim >= minSimilarity {
				class = sim
			}
		}
		if class > 0 {
			hits = append(hits, scored{p: p, score: class + float64(min(p.Popularity, 10_000))/100_000, class: class})
		}
	}
	slices.SortFunc(hits, func(a, b scored) int {
		if better(a, b) {
			return -1
		}
		return 1
	})
	out := make([]*Place, 0, len(hits)+1)
	for _, h := range hits {
		out = append(out, h.p)
	}
	// The PIN code itself is always offered: the words may name a place the
	// directory does not list under it.
	out = capPlaces(out, max(limit-1, 0))
	out = append(out, pinPlace)
	m := pinMatch(capPlaces(out, limit))
	if len(hits) == 0 {
		m.Class = classWords // the PIN code alone: the words named nothing in it
	}
	return m, true
}

// pinMatch is a match by PIN code: exact whenever there is one.
func pinMatch(places []*Place) Match {
	if len(places) == 0 {
		return Match{}
	}
	return Match{Places: places, Strong: true, Class: classExact}
}

// typedQuery is typed place words in their compared forms.
type typedQuery struct {
	tokens []string // each word; the last as typed, the others in their usual spelling
	norm   string   // the words as typed
	full   string   // the words, the last in its usual spelling too
	squash string
	tri    []uint64
}

// newTypedQuery prepares the words. triBuf, when given, is memory to hold
// their three-letter runs.
func newTypedQuery(tokens []string, triBuf []uint64) typedQuery {
	q := typedQuery{tokens: tokens, norm: strings.Join(tokens, " ")}
	q.full = q.norm
	if last := tokens[len(tokens)-1]; usual(last) != last {
		q.full = strings.TrimSuffix(q.norm, last) + usual(last)
	}
	q.squash = compact(q.norm)
	q.tri = trigramsInto(triBuf, q.full)
	return q
}

// class is the best class p's name earns for the typed words, or 0 when it
// matches none (typo tolerance is the caller's).
func (q *typedQuery) class(p *Place) float64 {
	switch {
	case p.norm == q.norm || p.norm == q.full:
		return classExact
	case p.squash == q.squash:
		return classSquashed
	case strings.HasPrefix(p.norm, q.norm):
		return classPrefix
	case len(q.squash) >= 4 && strings.HasPrefix(p.squash, q.squash):
		return classSquashedPre
	}
	// Every word starts a word of the name, or of the place's district or
	// state; at least one must be of the name.
	inName := 0
	for _, t := range q.tokens {
		switch {
		case startsAny(p.tokens, t):
			inName++
		case startsAny(p.ctx, t):
		default:
			return 0
		}
	}
	switch {
	case inName == 0:
		return 0
	case inName == len(q.tokens):
		return classWords
	}
	// The words of the name, without the town's.
	var b strings.Builder
	for _, t := range q.tokens {
		if startsAny(p.tokens, t) {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(t)
		}
	}
	switch name := b.String(); {
	case name == p.norm:
		return classNameInTown
	case strings.HasPrefix(p.norm, name):
		return classPrefixTown
	}
	return classWordsTown
}

func startsAny(words []string, prefix string) bool {
	for _, w := range words {
		if strings.HasPrefix(w, prefix) {
			return true
		}
	}
	return false
}

// matcher is one query's work: its scratch counts and the best places so far.
type matcher struct {
	d      *Dictionary
	prefer Prefer
	limit  int
	c      *counter
	top    []scored
	// viaName: this pass reads an older name or short form as the directory's.
	viaName bool
}

// seen marks a place already considered in this pass (a real count never
// reaches it: a query has far fewer three-letter runs).
const seen = math.MaxUint16

func (m *matcher) reset() {
	for _, i := range m.c.touched {
		m.c.counts[i] = 0
	}
	m.c.touched = m.c.touched[:0]
}

// run considers every place the words could name. limitClass, when set, caps
// the class a place can earn in this pass.
func (m *matcher) run(tokens []string, limitClass float64) {
	d, c := m.d, m.c
	q := newTypedQuery(tokens, c.tri)
	c.tri = q.tri[:0] // the same memory for the next keystroke
	// Sharing 0.3 of all three-letter runs needs at least 0.3 x |q| of them;
	// matches by name start always share the leading ones.
	need := min(max(1, (3*len(q.tri)+9)/10), math.MaxUint16-1)
	// add offers a place whose name earns class, or, with class 0, one that
	// shares common three-letter runs with the typed words.
	add := func(i int32, class float64, common int) {
		p := d.places[i]
		if class == 0 {
			if common < need {
				return
			}
			sim := float64(common) / float64(len(q.tri)+len(p.tri)-common)
			floor := minSimilarity
			if len(m.top) > 0 && m.top[0].class >= classStrong {
				floor = minSimilarityFill
			}
			if sim < floor {
				return
			}
			class = sim
		}
		if limitClass > 0 && class > limitClass {
			class = limitClass
		}
		m.top = insertTop(m.top, scored{p: p, score: class + m.adjust(p), class: class, viaName: m.viaName}, m.limit)
	}

	// 1. Curated places, PIN codes, districts and states: every place that
	// shares a three-letter run, counted.
	for _, t := range q.tri {
		for _, i := range d.postings[t] {
			if c.counts[i] == 0 {
				c.touched = append(c.touched, i)
			}
			c.counts[i]++
		}
	}
	for _, i := range c.touched {
		add(i, q.class(d.places[i]), int(c.counts[i]))
	}
	// From here the counts only mark places already considered.
	for _, i := range c.touched {
		c.counts[i] = seen
	}

	// 2. Areas with a word starting with a typed word, the rarest words first.
	if len(q.norm) >= 3 {
		type span struct{ lo, hi int }
		var spans []span
		for _, t := range tokens {
			if len(t) < 3 && !(len(tokens) > 1 && len(t) == 2 && isDigits(t)) {
				continue
			}
			lo := sort.Search(len(d.areaWords), func(k int) bool { return d.areaWords[k].word >= t })
			hi := lo + sort.Search(len(d.areaWords)-lo, func(k int) bool { return !strings.HasPrefix(d.areaWords[lo+k].word, t) })
			if hi > lo {
				spans = append(spans, span{lo, hi})
			}
		}
		slices.SortFunc(spans, func(a, b span) int { return (a.hi - a.lo) - (b.hi - b.lo) })
		budget := maxAreaScan
		for n, s := range spans {
			// One word is always read in full; further words while the budget lasts.
			if n > 0 && s.hi-s.lo > budget {
				break
			}
			budget -= s.hi - s.lo
			for k := s.lo; k < s.hi; k++ {
				i := d.areaWords[k].idx
				if c.counts[i] == seen {
					continue
				}
				// An area the words do not name stays open to a typo match.
				class := q.class(d.places[i])
				if class == 0 {
					continue
				}
				c.touched = append(c.touched, i)
				c.counts[i] = seen
				add(i, class, 0)
			}
		}
	}

	// 3. Areas with a typing slip, while places are still wanted: the areas
	// not yet considered that share at least half the typed three-letter
	// runs. The lists are counted, rarest first; the few very long lists
	// ("nag", "pur") are not read: an area that could still qualify without
	// them has its name compared instead.
	if len(q.norm) >= 5 && (len(m.top) < m.limit || m.top[len(m.top)-1].class < 1) {
		areaNeed := max(need, (len(q.tri)+1)/2)
		lists := append(c.lists[:0], q.tri...)
		c.lists = lists[:0]
		slices.SortFunc(lists, func(a, b uint64) int { return len(d.areaPostings[a]) - len(d.areaPostings[b]) })
		skipped := 0
		for skipped < areaNeed-minCounted && len(d.areaPostings[lists[len(lists)-1-skipped]]) > longList {
			skipped++
		}
		from := len(c.touched)
		for _, t := range lists[:len(lists)-skipped] {
			for _, i := range d.areaPostings[t] {
				switch n := c.counts[i]; {
				case n == seen:
				case n == 0:
					c.touched = append(c.touched, i)
					c.counts[i] = 1
				default:
					c.counts[i] = n + 1
				}
			}
		}
		for _, i := range c.touched[from:] {
			common := int(c.counts[i])
			if common < areaNeed-skipped {
				continue
			}
			if skipped > 0 {
				common = shared(q.tri, d.places[i].tri)
			}
			if common >= areaNeed {
				// The same letters spaced differently ("tnagar") are the name itself.
				add(i, q.class(d.places[i]), common)
			}
		}
	}
}

// longList: a three-letter run in more areas than this is not counted for
// typo matches while enough rarer runs remain.
const longList = 3000

// minCounted: an area's name is compared only once it shares this many of
// the counted runs.
const minCounted = 3

// adjust is the fixed part of a place's score: what it is and where.
//
//	+0.45  in the city being searched       +0.30  a curated city
//	+0.40  in the district being searched   +0.25  a state
//	+0.35  in the state being searched      +0.20  a district (to +0.25, by how urban)
//	India Post areas: -0.60 (curated places lead), a further -0.30 for a
//	branch office (a village), and up to +0.30 for how urban its PIN code
//	and district are; then popularity, up to +0.10.
func (m *matcher) adjust(p *Place) float64 {
	s := 0.0
	switch {
	case m.prefer.CityID != "" && p.CityID == m.prefer.CityID:
		s += 0.45
	case m.prefer.District != "" && p.district == m.prefer.District && p.state == m.prefer.State:
		s += 0.4
	case m.prefer.State != "" && p.state == m.prefer.State:
		s += 0.35
	}
	switch p.Kind {
	case "city":
		s += 0.3
	case "state":
		s += 0.25
	case "district":
		// Of two districts of one name, the more urban first ("Bengaluru
		// Urban" before "Bengaluru Rural").
		s += 0.2 + 0.05*p.urban
	case "area":
		s -= 0.6
		if p.Popularity == 0 {
			s -= 0.3
		}
		s += 0.3 * p.urban
	}
	return s + float64(min(p.Popularity, 10_000))/100_000
}

type scored struct {
	p       *Place
	score   float64
	class   float64
	viaName bool
}

func better(a, b scored) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	return a.p.ID < b.p.ID
}

// insertTop keeps the best limit hits, best first, each place once.
func insertTop(top []scored, h scored, limit int) []scored {
	for k, t := range top {
		if t.p == h.p {
			if !better(h, t) {
				return top
			}
			top = slices.Delete(top, k, k+1)
			break
		}
	}
	if len(top) == limit && !better(h, top[limit-1]) {
		return top
	}
	i := sort.Search(len(top), func(k int) bool { return better(h, top[k]) })
	top = slices.Insert(top, i, h)
	if len(top) > limit {
		top = top[:limit]
	}
	return top
}
