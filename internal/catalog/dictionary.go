// Package catalog serves the app configuration, form lists (amenities,
// furnishing items) and India's locations: the PIN code directory, curated
// localities and aliases, and the smart search box's suggestion dictionary,
// held in each API server's memory (section 21.4 B).
package catalog

import (
	"context"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"bricksmela/backend/internal/platform/geo"
)

// Place is one entry of the location dictionary.
type Place struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Curated by staff: city, locality, landmark (an alias). From the
	// India Post directory: pincode, area (a post office's place name) and
	// district. Fixed: state (the 36 states and union territories, which
	// scope a search with no other place). Curated places always rank first.
	Kind    string  `json:"kind"`
	City    string  `json:"city"`
	State   string  `json:"state"`
	Pincode *string `json:"pincode"`
	// Pincodes are all of a locality's or district's PIN codes.
	Pincodes   []string `json:"-"`
	CityID     string   `json:"-"`
	LocalityID string   `json:"-"`
	Lat        float64  `json:"-"`
	Lng        float64  `json:"-"`
	Popularity int      `json:"-"`
	// RadiusKm covers a district from its centre (saved-search alerts).
	RadiusKm int `json:"-"`

	norm   string
	tokens []string
	tri    []uint64 // sorted, distinct trigram keys of norm
	squash string   // norm without spaces
	// ctx are the words of the place's city or district and its state: a
	// typed word may name them ("anna nagar chennai").
	ctx             []string
	district, state string // normalised City and State
	// urban, for an India Post area or district: how much of its PIN code
	// and district are head and sub offices (towns) rather than branch
	// offices (villages).
	urban float64
	// metro, for an India Post area: the city whose General Post Office heads
	// its postal region (the first three digits of the PIN code). New Town
	// is in the district 24 Paraganas North, and in Kolkata's region.
	metro string
}

// Dictionary is an immutable snapshot of every searchable place.
type Dictionary struct {
	places   []*Place
	byID     map[string]*Place
	byPin    map[string][]*Place
	pins     []string           // every PIN code, sorted
	postings map[uint64][]int32 // curated places, PIN codes and districts
	// India Post areas: every word, sorted (prefix search), and trigram
	// postings for typos.
	areaWords    []areaWord
	areaPostings map[uint64][]int32
	scratch      sync.Pool // *counter sized to places
	version      string
}

// areaWord is one word of an area's name.
type areaWord struct {
	word string
	idx  int32
}

// counter is reusable per-keystroke scratch: shared-trigram counts per place
// and the places touched, so nothing is allocated per candidate.
type counter struct {
	counts  []uint16
	touched []int32
	// Reused between keystrokes so a suggestion allocates only what it
	// returns: the best places so far, the typed words' three-letter runs,
	// and those runs ordered by how many areas have them.
	top   []scored
	tri   []uint64
	lists []uint64
}

// Lookup returns a place by ID.
func (d *Dictionary) Lookup(id string) (*Place, bool) {
	if d == nil { // not loaded yet: nothing is known
		return nil, false
	}
	p, ok := d.byID[id]
	return p, ok
}

// Size is the number of places.
func (d *Dictionary) Size() int {
	if d == nil {
		return 0
	}
	return len(d.places)
}

// trigrams returns the sorted distinct trigram keys of s, as pg_trgm forms
// them (two leading spaces, one trailing). Each key packs three runes.
func trigrams(s string) []uint64 { return trigramsInto(nil, s) }

// trigramsInto is trigrams written into buf's memory when it is large enough.
func trigramsInto(buf []uint64, s string) []uint64 {
	r := []rune("  " + s + " ")
	out := buf[:0]
	if cap(out) < len(r) {
		out = make([]uint64, 0, len(r))
	}
	for i := 0; i+3 <= len(r); i++ {
		out = append(out, uint64(r[i])<<42|uint64(r[i+1])<<21|uint64(r[i+2]))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func build(places []*Place, version string) *Dictionary {
	d := &Dictionary{byID: map[string]*Place{}, byPin: map[string][]*Place{}, postings: map[uint64][]int32{},
		areaPostings: map[uint64][]int32{}, version: version}
	// Some 800 district and state names are shared by 1.9 lakh places.
	names, ctxs := map[string]string{}, map[string][]string{}
	context := func(s string) string {
		if v, ok := names[s]; ok {
			return v
		}
		v := normalise(s)
		names[s] = v
		return v
	}
	contextWords := func(district, state, metro string) []string {
		key := district + "|" + state + "|" + metro
		if v, ok := ctxs[key]; ok {
			return v
		}
		v := append(strings.Fields(district), strings.Fields(state)...)
		for _, w := range strings.Fields(metro) {
			if !slices.Contains(v, w) {
				v = append(v, w)
			}
		}
		v = slices.Clip(v)
		ctxs[key] = v
		return v
	}
	for _, p := range places {
		if _, dup := d.byID[p.ID]; dup {
			continue
		}
		p.tokens = words(p.Name, true)
		p.norm = strings.Join(p.tokens, " ")
		p.tri = trigrams(p.norm)
		p.squash = compact(p.norm)
		p.district, p.state = context(p.City), context(p.State)
		if p.Kind == "district" || p.Kind == "city" {
			p.district = ""
		}
		if p.Kind != "state" {
			p.ctx = contextWords(p.district, p.state, p.metro)
		}
		if p.Kind == "pincode" {
			d.pins = append(d.pins, p.Name)
		}
		idx := int32(len(d.places)) // #nosec G115 -- a few lakh places at most, far below 2^31
		d.places = append(d.places, p)
		d.byID[p.ID] = p
		if p.Pincode != nil {
			d.byPin[*p.Pincode] = append(d.byPin[*p.Pincode], p)
		}
		postings := d.postings
		if p.Kind == "area" {
			postings = d.areaPostings
			for k, w := range p.tokens {
				if !slices.Contains(p.tokens[:k], w) {
					d.areaWords = append(d.areaWords, areaWord{w, idx})
				}
			}
		}
		for _, t := range p.tri {
			postings[t] = append(postings[t], idx)
		}
	}
	slices.SortFunc(d.areaWords, func(a, b areaWord) int {
		if c := strings.Compare(a.word, b.word); c != 0 {
			return c
		}
		return int(a.idx - b.idx)
	})
	slices.Sort(d.pins)
	n := len(d.places)
	d.scratch.New = func() any { return &counter{counts: make([]uint16, n)} }
	return d
}

// shared counts the trigrams two sorted distinct lists have in common.
func shared(a, b []uint64) int {
	common, i, j := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			common++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	return common
}

// jaccard compares two sorted distinct trigram lists.
func jaccard(a, b []uint64) float64 {
	common, i, j := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			common++
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	union := len(a) + len(b) - common
	if union == 0 {
		return 0
	}
	return float64(common) / float64(union)
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func capPlaces(p []*Place, n int) []*Place {
	if len(p) > n {
		return p[:n]
	}
	return p
}

// Locations keeps the current dictionary and reloads it after staff edits.
type Locations struct {
	pool *pgxpool.Pool
	cur  atomic.Pointer[Dictionary]
}

// NewLocations returns Locations with an empty dictionary; Load fills it.
func NewLocations(pool *pgxpool.Pool) *Locations {
	l := &Locations{pool: pool}
	l.cur.Store(build(nil, ""))
	return l
}

// Dict is the current dictionary (never nil).
func (l *Locations) Dict() *Dictionary { return l.cur.Load() }

// Load reads every city, locality, alias and PIN code.
func (l *Locations) Load(ctx context.Context) error {
	version, err := l.versionNow(ctx)
	if err != nil {
		return err
	}
	var places []*Place
	rows, err := l.pool.Query(ctx, `SELECT id, name, state, coalesce(ST_Y(centre::geometry), 0), coalesce(ST_X(centre::geometry), 0), popularity
		FROM catalog.cities`)
	if err != nil {
		return err
	}
	for rows.Next() {
		p := &Place{Kind: "city"}
		var id string
		if err := rows.Scan(&id, &p.Name, &p.State, &p.Lat, &p.Lng, &p.Popularity); err != nil {
			rows.Close()
			return err
		}
		p.ID, p.CityID, p.City = "city:"+id, id, p.Name
		places = append(places, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = l.pool.Query(ctx, `SELECT l.id, l.name, c.id, c.name, c.state, l.pincodes, ST_Y(l.centre::geometry), ST_X(l.centre::geometry), l.popularity
		FROM catalog.localities l JOIN catalog.cities c ON c.id = l.city_id WHERE l.active`)
	if err != nil {
		return err
	}
	localities := map[string]*Place{}
	for rows.Next() {
		p := &Place{Kind: "locality"}
		var id string
		var pins []string
		if err := rows.Scan(&id, &p.Name, &p.CityID, &p.City, &p.State, &pins, &p.Lat, &p.Lng, &p.Popularity); err != nil {
			rows.Close()
			return err
		}
		p.ID, p.LocalityID = "loc:"+id, id
		if len(pins) > 0 {
			pin := pins[0]
			p.Pincode = &pin
			p.Pincodes = pins
		}
		localities[id] = p
		places = append(places, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	rows, err = l.pool.Query(ctx, `SELECT id, locality_id, alias FROM catalog.locality_aliases`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id, locID, alias string
		if err := rows.Scan(&id, &locID, &alias); err != nil {
			rows.Close()
			return err
		}
		loc, ok := localities[locID]
		if !ok {
			continue
		}
		a := *loc
		a.ID, a.Name, a.Kind = "lmk:"+id, alias, "landmark"
		places = append(places, &a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// One entry per PIN code, centred on the median of its post offices: the
	// India Post directory has misplaced offices (in the real file 1,718 PIN
	// codes have an average more than 25 km from their median), and a median
	// ignores them. No coordinates at all: 0, 0 (searched by PIN code).
	// Delivery offices first: non-delivery offices are often misplaced (for
	// 700091 two of three sit 30 km away).
	rows, err = l.pool.Query(ctx, `SELECT pincode, min(district), min(state),
			coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY ST_Y(location::geometry)) FILTER (WHERE delivery),
				percentile_cont(0.5) WITHIN GROUP (ORDER BY ST_Y(location::geometry)), 0),
			coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY ST_X(location::geometry)) FILTER (WHERE delivery),
				percentile_cont(0.5) WITHIN GROUP (ORDER BY ST_X(location::geometry)), 0)
		FROM catalog.pincodes WHERE active GROUP BY pincode`)
	if err != nil {
		return err
	}
	for rows.Next() {
		p := &Place{Kind: "pincode"}
		var pin string
		if err := rows.Scan(&pin, &p.City, &p.State, &p.Lat, &p.Lng); err != nil {
			rows.Close()
			return err
		}
		p.ID, p.Name, p.Pincode = "pin:"+pin, pin, &pin
		places = append(places, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	more, err := l.postOfficePlaces(ctx, places)
	if err != nil {
		return err
	}
	more = append(more, statePlaces()...)
	l.cur.Store(build(append(places, more...), version))
	return nil
}

// India Post writes an office's type after its name, in three ways:
// "Koramangala S.O", "Indiranagar S.O (Bengaluru)" and "Saket SO South
// Delhi". The place is named without the type and the town after it. GPO
// stays: "Kolkata GPO" is a landmark of its own.
var (
	// A trailing type: sub, branch or head office and their
	// extra-departmental forms.
	officeType = regexp.MustCompile(`(?i)[\s.,-]+(?:e\.?\s?d\.?\s?)?([sbh])\.?\s?o\.?$`)
	// The type, then the town in brackets.
	officeTown = regexp.MustCompile(`(?i)^(.+?)[\s.,-]+(?:e\.?\s?d\.?\s?)?(?:d\.?)?([sbh])\.?\s?o\.?\s*\([^()]*\)$`)
	// The type in capitals, then the town.
	officeMid = regexp.MustCompile(`^(.+?)\s+([SBH])\.?O\.?\s+[A-Z].*$`)
	// A trailing "PO" (post office).
	postOffice = regexp.MustCompile(`(?i)[\s.,-]+p\.?\s?o\.?$`)
)

// office splits a post office's name into the place's name and the office's
// rank: 30 for a head office or GPO, 20 for a sub office, 0 for a branch
// office or a name with no type (both mostly villages). "Koramangala VI Bk
// S.O" is "Koramangala VI Bk", 20.
func office(name string) (place string, rank int) {
	n := strings.TrimSpace(name)
	// A general post office keeps its name: the "P.O." in "G.P.O." is not
	// a type to cut off.
	if p := plain(n); p == "gpo" || strings.HasSuffix(p, " gpo") || strings.HasSuffix(p, " g p o") {
		return n, 30
	}
	kind := ""
	if m := officeTown.FindStringSubmatch(n); m != nil {
		n, kind = m[1], m[2]
	} else if m := officeMid.FindStringSubmatch(n); m != nil {
		n, kind = m[1], m[2]
	} else if m := officeType.FindStringSubmatch(n); m != nil {
		n, kind = officeType.ReplaceAllString(n, ""), m[1]
	} else if postOffice.MatchString(n) {
		n, kind = postOffice.ReplaceAllString(n, ""), "s"
	}
	n = strings.TrimSpace(n)
	switch strings.ToLower(kind) {
	case "h":
		rank = 30
	case "s":
		rank = 20
	}
	return n, rank
}

// gpoCity is the city a General Post Office is named for ("Kolkata GPO",
// "Bengaluru G.P.O."), normalised.
func gpoCity(officeName string) (city string, ok bool) {
	p := plain(officeName)
	for _, suffix := range []string{" gpo", " g p o"} {
		if strings.HasSuffix(p, suffix) {
			city = normalise(strings.TrimSuffix(p, suffix))
			// "Ndc Mumbai GPO" is a delivery centre, not the city's office.
			return city, city != "" && !strings.HasPrefix(city, "ndc ") && !strings.HasPrefix(city, "nodal ")
		}
	}
	return "", false
}

// areaName is a post office's name as a place.
func areaName(name string) string {
	place, _ := office(name)
	return place
}

// slug is a stable ID part: a reload or monthly import keeps saved searches.
func slug(s string) string { return strings.ReplaceAll(plain(s), " ", "-") }

// maxAreaDriftKm: an office placed farther than this from its PIN code's
// centre is taken to be misplaced in the directory, and its PIN centre is used.
const maxAreaDriftKm = 15

// postOfficePlaces makes the India Post directory searchable by name: every
// post office as an area at its own point (or its PIN code's centre), and
// every district as a place covering exactly its PIN codes. A curated
// locality or city of the same name replaces them.
func (l *Locations) postOfficePlaces(ctx context.Context, curated []*Place) ([]*Place, error) {
	pins := map[string]*Place{}
	curatedAt := map[string]bool{} // normalised name + PIN code of curated localities
	cities := map[string]bool{}    // normalised name + state of curated cities
	for _, p := range curated {
		switch p.Kind {
		case "pincode":
			pins[*p.Pincode] = p
		case "locality":
			for _, pin := range p.Pincodes {
				curatedAt[normalise(p.Name)+"|"+pin] = true
			}
		case "city":
			cities[normalise(p.Name)+"|"+normalise(p.State)] = true
		}
	}
	rows, err := l.pool.Query(ctx, `SELECT pincode, office_name, district, state,
			coalesce(ST_Y(location::geometry), 0), coalesce(ST_X(location::geometry), 0)
		FROM catalog.pincodes WHERE active ORDER BY pincode, office_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// 1.6 lakh offices share some 750 district and 37 state names.
	names := map[string]string{}
	intern := func(s string) string {
		if v, ok := names[s]; ok {
			return v
		}
		names[s] = s
		return s
	}
	var out []*Place
	seen := map[string]*Place{}
	type district struct {
		p    *Place
		pins []string
		// Offices, and how many are head or sub offices.
		offices, towns int
	}
	// The same, per PIN code.
	type tally struct{ offices, towns int }
	pinOffices := map[string]*tally{}
	areaDistrict := map[*Place]*district{}
	// The city of each postal region that has a General Post Office.
	regionCity := map[string]string{}
	districts := map[string]*district{}
	var order []string
	for rows.Next() {
		var pin, officeName, dist, state string
		var lat, lng float64
		if err := rows.Scan(&pin, &officeName, &dist, &state, &lat, &lng); err != nil {
			return nil, err
		}
		centre := pins[pin]
		name, rank := office(officeName)
		var in *district
		if dk := normalise(dist) + "|" + normalise(state); dist != "" {
			d, ok := districts[dk]
			if !ok {
				d = &district{p: &Place{Kind: "district", ID: "dist:" + slug(state) + ":" + slug(dist), Name: dist, City: dist, State: state}}
				districts[dk] = d
				order = append(order, dk)
			}
			if len(d.pins) == 0 || d.pins[len(d.pins)-1] != pin {
				d.pins = append(d.pins, pin)
			}
			in = d
			d.offices++
			if rank > 0 {
				d.towns++
			}
		}
		if city, isGPO := gpoCity(officeName); isGPO {
			if cur := regionCity[pin[:3]]; cur == "" {
				regionCity[pin[:3]] = city
			} else if !strings.Contains(" "+cur+" ", " "+city+" ") {
				regionCity[pin[:3]] = cur + " " + city
			}
		}
		pt := pinOffices[pin]
		if pt == nil {
			pt = &tally{}
			pinOffices[pin] = pt
		}
		pt.offices++
		if rank > 0 {
			pt.towns++
		}
		dist, state = intern(dist), intern(state)
		key := normalise(name) + "|" + pin
		if name == "" || curatedAt[key] {
			continue
		}
		// Two offices of one name in one PIN code are one place, with the
		// higher rank ("Kolkata Airport" and "Kolkata Airport PO").
		if same := seen[key]; same != nil {
			same.Popularity = max(same.Popularity, rank)
			continue
		}
		// Head and sub offices serve towns and neighbourhoods; branch offices
		// are mostly villages: "Andheri" is Mumbai's before a village's.
		p := &Place{Kind: "area", ID: "po:" + pin + ":" + slug(name), Name: name, City: dist, State: state, Popularity: rank}
		seen[key] = p
		if in != nil {
			areaDistrict[p] = in
		}
		pc := pin
		p.Pincode = &pc
		switch {
		case lat != 0 && (centre == nil || centre.Lat == 0 || geo.DistanceKm(lat, lng, centre.Lat, centre.Lng) <= maxAreaDriftKm):
			p.Lat, p.Lng = lat, lng
		case centre != nil:
			p.Lat, p.Lng = centre.Lat, centre.Lng
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// How urban each area is: the share of head and sub offices in its PIN
	// code and in its district, averaged. Kolkata's are all sub offices (1);
	// a rural PIN code is one sub office among many branch offices.
	for _, p := range out {
		u, n := 0.0, 0
		if t := pinOffices[*p.Pincode]; t != nil && t.offices > 0 {
			u, n = u+float64(t.towns)/float64(t.offices), n+1
		}
		if d := areaDistrict[p]; d != nil && d.offices > 0 {
			u, n = u+float64(d.towns)/float64(d.offices), n+1
		}
		if n > 0 {
			p.urban = u / float64(n)
		}
		p.metro = regionCity[(*p.Pincode)[:3]]
	}
	for _, dk := range order {
		d := districts[dk]
		if cities[dk] {
			continue // a curated city of that name covers it better
		}
		// The district's centre: the median of its PIN codes' centres.
		var lats, lngs []float64
		for _, pin := range d.pins {
			if c := pins[pin]; c != nil && (c.Lat != 0 || c.Lng != 0) {
				lats, lngs = append(lats, c.Lat), append(lngs, c.Lng)
			}
		}
		if len(lats) > 0 {
			slices.Sort(lats)
			slices.Sort(lngs)
			d.p.Lat, d.p.Lng = lats[len(lats)/2], lngs[len(lngs)/2]
			far := 0.0
			for _, pin := range d.pins {
				if c := pins[pin]; c != nil && (c.Lat != 0 || c.Lng != 0) {
					far = max(far, geo.DistanceKm(d.p.Lat, d.p.Lng, c.Lat, c.Lng))
				}
			}
			d.p.RadiusKm = min(int(math.Ceil(far))+2, 500)
		}
		d.p.Pincodes = d.pins
		if d.offices > 0 {
			d.p.urban = float64(d.towns) / float64(d.offices)
		}
		out = append(out, d.p)
	}
	return out, nil
}

func (l *Locations) versionNow(ctx context.Context) (string, error) {
	// Triggers bump one row on any change to location data, so this check
	// is a primary-key read, not a scan.
	var v int64
	err := l.pool.QueryRow(ctx, `SELECT version FROM catalog.meta`).Scan(&v)
	return strconv.FormatInt(v, 10), err
}

// Watch reloads within seconds of a staff edit (section 21.4 B).
func (l *Locations) Watch(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			v, err := l.versionNow(ctx)
			if err != nil || v == l.Dict().version {
				continue
			}
			if err := l.Load(ctx); err != nil {
				slog.WarnContext(ctx, "location dictionary reload failed", "err", err)
			}
		}
	}
}

// Located is where a listing is, for search: its city and locality IDs and a
// point. Exact is true only for the publisher's own GPS pin (BR-29).
type Located struct {
	CityID     string
	LocalityID string
	City       string
	State      string
	Lat, Lng   float64
	Exact      bool
}

// Resolve places a listing from its PIN code and locality name: the curated
// locality with that PIN code and the closest name, else the PIN code's
// centre. ok is false when the PIN code is unknown.
func (d *Dictionary) Resolve(pincode, locality string) (Located, bool) {
	if d == nil {
		return Located{}, false
	}
	want := normalise(locality)
	var best *Place
	bestScore := 0.0
	var pin *Place
	for _, p := range d.byPin[pincode] {
		switch p.Kind {
		case "pincode":
			pin = p
		case "locality":
			s := jaccard(trigrams(want), p.tri)
			if p.norm == want {
				s = 2
			}
			if best == nil || s > bestScore {
				best, bestScore = p, s
			}
		}
	}
	if pin == nil {
		pin = d.byID["pin:"+pincode]
	}
	switch {
	case best != nil && (bestScore >= 0.3 || pin == nil):
		return Located{CityID: best.CityID, LocalityID: best.LocalityID, City: best.City, State: best.State,
			Lat: best.Lat, Lng: best.Lng}, true
	case pin != nil && (pin.Lat != 0 || pin.Lng != 0):
		l := Located{City: pin.City, State: pin.State, Lat: pin.Lat, Lng: pin.Lng}
		// The PIN code's district usually names its city.
		for _, c := range d.places {
			if c.Kind == "city" && strings.EqualFold(c.Name, pin.City) && strings.EqualFold(c.State, pin.State) {
				l.CityID, l.City = c.CityID, c.Name
				break
			}
		}
		return l, true
	}
	return Located{}, false
}

// Near returns up to n localities within km of a point, most popular first,
// excluding one place ID (the searched place).
func (d *Dictionary) Near(lat, lng, km float64, n int, exclude string) []*Place {
	if d == nil {
		return nil
	}
	type hit struct {
		p    *Place
		dist float64
	}
	var hits []hit
	for _, p := range d.places {
		if p.Kind != "locality" || p.ID == exclude {
			continue
		}
		if dist := geo.DistanceKm(lat, lng, p.Lat, p.Lng); dist <= km {
			hits = append(hits, hit{p, dist})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].p.Popularity != hits[j].p.Popularity {
			return hits[i].p.Popularity > hits[j].p.Popularity
		}
		return hits[i].dist < hits[j].dist
	})
	out := []*Place{}
	for _, h := range hits {
		if len(out) == n {
			break
		}
		out = append(out, h.p)
	}
	return out
}

// Popular returns a city's most popular localities.
func (d *Dictionary) Popular(cityID string, n int) []*Place {
	if d == nil {
		return nil
	}
	var list []*Place
	for _, p := range d.places {
		if p.Kind == "locality" && p.CityID == cityID {
			list = append(list, p)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Popularity != list[j].Popularity {
			return list[i].Popularity > list[j].Popularity
		}
		return list[i].Name < list[j].Name
	})
	if len(list) > n {
		list = list[:n]
	}
	if list == nil {
		list = []*Place{}
	}
	return list
}

// NewDictionary builds a dictionary from places, for tools and tests that
// have no database.
func NewDictionary(places []*Place) *Dictionary { return build(places, "") }
