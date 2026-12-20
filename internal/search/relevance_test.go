package search

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/platform/db"
)

// evalCase is one typed query and what a person typing it is looking for.
// A result is relevant when its place ID starts with one of want: IDs are
// structured ("state:goa", "dist:west-bengal:kolkata", "pin:560034",
// "po:560034:koramangala"), so "po:560034:" means any area of that PIN code.
type evalCase struct {
	class string
	q     string
	want  []string
	// none: the query names no real place; anything returned is irrelevant.
	none bool
	// pinPrefix: a partly typed PIN code; every result must be a PIN code
	// starting with it (never a numerically similar one).
	pinPrefix string
	// The filters the words name (intent class), as "category=pg,bhk=bhk2".
	filters string
}

// evalSet is the search quality set: realistic typed queries against the real
// India Post directory with no staff curation, the state the product
// launches in. Ground truth was read from the directory itself.
var evalSet = []evalCase{
	// Exact names.
	{class: "exact", q: "koramangala", want: []string{"po:560034:koramangala"}},
	{class: "exact", q: "whitefield", want: []string{"po:560066:"}},
	{class: "exact", q: "andheri", want: []string{"po:400053:", "po:400069:", "po:400058:"}},
	{class: "exact", q: "indiranagar", want: []string{"po:560038:"}},
	{class: "exact", q: "connaught place", want: []string{"po:110001:connaught"}},
	{class: "exact", q: "kolkata", want: []string{"dist:west-bengal:kolkata"}},
	{class: "exact", q: "pune", want: []string{"dist:maharashtra:pune"}},
	{class: "exact", q: "hyderabad", want: []string{"dist:telangana:hyderabad"}},
	{class: "exact", q: "chennai", want: []string{"dist:tamil-nadu:chennai"}},
	{class: "exact", q: "west bengal", want: []string{"state:west-bengal"}},
	{class: "exact", q: "delhi", want: []string{"state:delhi"}},
	{class: "exact", q: "goa", want: []string{"state:goa"}},
	{class: "exact", q: "contai", want: []string{"po:721401:contai"}},
	{class: "exact", q: "yelahanka", want: []string{"po:560064:"}},
	{class: "exact", q: "banashankari", want: []string{"po:560050:", "po:560085:"}},
	{class: "exact", q: "kharagpur", want: []string{"po:721301:"}},
	{class: "exact", q: "gachibowli", want: []string{"po:500032:"}},
	{class: "exact", q: "kothrud", want: []string{"po:411038:"}},
	{class: "exact", q: "saket", want: []string{"po:110017:"}},
	{class: "exact", q: "behala", want: []string{"po:700034:"}},
	{class: "exact", q: "haldia", want: []string{"po:721604:"}},
	{class: "exact", q: "Indiranagar", want: []string{"po:560038:"}},
	{class: "exact", q: "  KORAMANGALA  ", want: []string{"po:560034:koramangala"}},

	// Misspelled.
	{class: "typo", q: "koramangla", want: []string{"po:560034:"}},
	{class: "typo", q: "whitefeild", want: []string{"po:560066:"}},
	{class: "typo", q: "indranagar", want: []string{"po:560038:"}},
	{class: "typo", q: "kolkta", want: []string{"dist:west-bengal:kolkata"}},
	{class: "typo", q: "chenai", want: []string{"dist:tamil-nadu:chennai"}},
	{class: "typo", q: "hydrabad", want: []string{"dist:telangana:hyderabad"}},
	{class: "typo", q: "yelhanka", want: []string{"po:560064:"}},
	{class: "typo", q: "conaught place", want: []string{"po:110001:connaught"}},
	{class: "typo", q: "gachibouli", want: []string{"po:500032:"}},
	{class: "typo", q: "kharagpor", want: []string{"po:721301:"}},
	{class: "typo", q: "banglore", want: []string{"dist:karnataka:bengaluru-urban"}},
	{class: "typo", q: "gurgoan", want: []string{"dist:haryana:gurugram", "po:122001:"}},
	{class: "typo", q: "mumbay", want: []string{"dist:maharashtra:mumbai"}},

	// Partly typed.
	{class: "partial", q: "koram", want: []string{"po:560034:", "po:560095:"}},
	{class: "partial", q: "whitef", want: []string{"po:560066:"}},
	{class: "partial", q: "kolk", want: []string{"dist:west-bengal:kolkata"}},
	{class: "partial", q: "hyd", want: []string{"dist:telangana:hyderabad"}},
	{class: "partial", q: "beng", want: []string{"dist:karnataka:bengaluru-urban"}},
	{class: "partial", q: "mum", want: []string{"dist:maharashtra:mumbai"}},
	{class: "partial", q: "yelah", want: []string{"po:560064:"}},
	{class: "partial", q: "banash", want: []string{"po:560050:", "po:560085:"}},
	{class: "partial", q: "gachi", want: []string{"po:500032:"}},
	{class: "partial", q: "west b", want: []string{"state:west-bengal"}},
	{class: "partial", q: "andheri e", want: []string{"po:400069:"}},

	// Older names, short forms and other common words for a place.
	{class: "alias", q: "calcutta", want: []string{"dist:west-bengal:kolkata"}},
	{class: "alias", q: "bangalore", want: []string{"dist:karnataka:bengaluru-urban"}},
	{class: "alias", q: "bombay", want: []string{"dist:maharashtra:mumbai"}},
	{class: "alias", q: "madras", want: []string{"dist:tamil-nadu:chennai"}},
	{class: "alias", q: "gurgaon", want: []string{"dist:haryana:gurugram", "po:122001:"}},
	{class: "alias", q: "vizag", want: []string{"dist:andhra-pradesh:visakhapatanam"}},
	{class: "alias", q: "trivandrum", want: []string{"dist:kerala:thiruvananthapuram"}},
	{class: "alias", q: "poona", want: []string{"dist:maharashtra:pune"}},
	{class: "alias", q: "baroda", want: []string{"dist:gujarat:vadodara"}},
	{class: "alias", q: "mysore", want: []string{"dist:karnataka:mysuru"}},
	{class: "alias", q: "allahabad", want: []string{"dist:uttar-pradesh:prayagraj"}},
	{class: "alias", q: "orissa", want: []string{"state:odisha"}},
	{class: "alias", q: "pondicherry", want: []string{"state:puducherry"}},
	{class: "alias", q: "blr", want: []string{"dist:karnataka:bengaluru-urban"}},
	{class: "alias", q: "wb", want: []string{"state:west-bengal"}},
	{class: "alias", q: "salt lake", want: []string{"po:700064:", "po:700091:", "po:700106:"}},
	{class: "alias", q: "saltlake", want: []string{"po:700064:", "po:700091:", "po:700106:"}},
	{class: "alias", q: "mg road", want: []string{"po:560001:mahatma", "po:334001:m", "po:504296:m"}},
	{class: "alias", q: "sector 62 noida", want: []string{"po:201309:"}},
	{class: "alias", q: "noida sec 62", want: []string{"po:201309:"}},
	{class: "alias", q: "rohini sec 11", want: []string{"po:110085:rohini"}},
	{class: "alias", q: "electronic city", want: []string{"po:560100:"}},
	{class: "alias", q: "tnagar", want: []string{"po:625531:t"}},

	// Other scripts and accents.
	{class: "script", q: "Kolkāta", want: []string{"dist:west-bengal:kolkata"}},
	{class: "script", q: "कोलकाता", want: []string{"dist:west-bengal:kolkata"}},
	{class: "script", q: "কলকাতা", want: []string{"dist:west-bengal:kolkata"}},
	{class: "script", q: "मुंबई", want: []string{"dist:maharashtra:mumbai"}},
	{class: "script", q: "दिल्ली", want: []string{"state:delhi"}},
	{class: "script", q: "पुणे", want: []string{"dist:maharashtra:pune"}},
	{class: "script", q: "ಬೆಂಗಳೂರು", want: []string{"dist:karnataka:bengaluru-urban"}},
	{class: "script", q: "சென்னை", want: []string{"dist:tamil-nadu:chennai"}},
	{class: "script", q: "హైదరాబాద్", want: []string{"dist:telangana:hyderabad"}},
	{class: "script", q: "खड़गपुर", want: []string{"po:721301:"}},

	// More than one word.
	{class: "multiword", q: "andheri east", want: []string{"po:400069:"}},
	{class: "multiword", q: "bandra west", want: []string{"po:400050:"}},
	{class: "multiword", q: "vasant kunj", want: []string{"po:110070:"}},
	{class: "multiword", q: "banjara hills", want: []string{"po:500034:"}},
	{class: "multiword", q: "park street kolkata", want: []string{"po:700016:park"}},
	{class: "multiword", q: "hsr layout", want: []string{"po:560102:"}},
	{class: "multiword", q: "new town kolkata", want: []string{"po:700156:", "po:700163:", "po:700161:"}},
	{class: "multiword", q: "anna nagar chennai", want: []string{"po:600040:"}},
	{class: "multiword", q: "viman nagar pune", want: []string{"po:411014:"}},
	{class: "multiword", q: "east andheri", want: []string{"po:400069:"}},

	// A whole PIN code.
	{class: "pin", q: "721211", want: []string{"pin:721211"}},
	{class: "pin", q: "700091", want: []string{"pin:700091"}},
	{class: "pin", q: "560034", want: []string{"pin:560034"}},
	{class: "pin", q: "110001", want: []string{"pin:110001"}},
	{class: "pin", q: " 721 211 ", want: []string{"pin:721211"}},

	// A partly typed PIN code: only PIN codes that start with it.
	{class: "pinPartial", q: "72121", pinPrefix: "72121"},
	{class: "pinPartial", q: "7000", pinPrefix: "7000"},
	{class: "pinPartial", q: "5600", pinPrefix: "5600"},
	{class: "pinPartial", q: "110", pinPrefix: "110"},

	// A PIN code and words together.
	{class: "pinKeyword", q: "koramangala 560034", want: []string{"po:560034:koramangala", "pin:560034"}},
	{class: "pinKeyword", q: "560034 koramangala", want: []string{"po:560034:koramangala", "pin:560034"}},
	{class: "pinKeyword", q: "contai 721401", want: []string{"po:721401:contai", "pin:721401"}},
	{class: "pinKeyword", q: "pin 721211", want: []string{"pin:721211"}},

	// Not a PIN code, or no such place: nothing may be offered.
	{class: "invalid", q: "000000", none: true},
	{class: "invalid", q: "999999", none: true},
	{class: "invalid", q: "7000911", none: true},
	{class: "invalid", q: "12345678", none: true},
	{class: "invalid", q: "zzzzqqq", none: true},
	{class: "invalid", q: "xqzvkjw", none: true},
	{class: "invalid", q: "!!!", none: true},

	// Many places share the name: the best known one leads.
	{class: "ambiguous", q: "gurgaon", want: []string{"po:122001:", "dist:haryana:gurugram"}},
	{class: "ambiguous", q: "dwarka", want: []string{"po:110075:", "po:361335:"}},
	{class: "ambiguous", q: "jayanagar", want: []string{"po:560041:"}},
	{class: "ambiguous", q: "hebbal", want: []string{"po:560024:"}},
	{class: "ambiguous", q: "aundh", want: []string{"po:411067:", "po:411007:", "po:411027:"}},
	{class: "ambiguous", q: "adyar", want: []string{"po:600020:"}},
	{class: "ambiguous", q: "noida", want: []string{"po:201301:"}},
	{class: "ambiguous", q: "new delhi", want: []string{"dist:delhi:new-delhi"}},

	// What kind of home, and where, in one line.
	{class: "intent", q: "pg in koramangala", want: []string{"po:560034:"}, filters: "category=pg"},
	{class: "intent", q: "2bhk kolkata", want: []string{"dist:west-bengal:kolkata"}, filters: "bhk=bhk2"},
	{class: "intent", q: "2 bhk flat in andheri east under 30k", want: []string{"po:400069:"}, filters: "category=flat,bhk=bhk2,rentMax=3000000"},
	{class: "intent", q: "girls hostel pune", want: []string{"dist:maharashtra:pune"}, filters: "category=hostel,gender=female"},
	{class: "intent", q: "1 rk near 560034", want: []string{"pin:560034"}, filters: "bhk=rk1"},
	{class: "intent", q: "furnished flat whitefield", want: []string{"po:560066:"}, filters: "category=flat,furnishing=furnished"},
	{class: "intent", q: "pg near 721211", want: []string{"pin:721211"}, filters: "category=pg"},
	{class: "intent", q: "house for rent in kharagpur below 8000", want: []string{"po:721301:"}, filters: "category=house,rentMax=800000"},
	{class: "intent", q: "villa goa", want: []string{"state:goa"}, filters: "category=villa"},
	{class: "intent", q: "roommate hsr layout", want: []string{"po:560102:"}, filters: "category=roommate"},
}

// filterText is a query's filters in the eval set's own form.
func filterText(f Filters) string {
	var parts []string
	if f.Category != nil {
		parts = append(parts, "category="+*f.Category)
	}
	if len(f.BHK) > 0 {
		parts = append(parts, "bhk="+strings.Join(f.BHK, "+"))
	}
	if f.RentMaxPaise != nil {
		parts = append(parts, fmt.Sprintf("rentMax=%d", *f.RentMaxPaise))
	}
	if f.Gender != nil {
		parts = append(parts, "gender="+*f.Gender)
	}
	if len(f.Furnishing) > 0 {
		parts = append(parts, "furnishing="+strings.Join(f.Furnishing, "+"))
	}
	return strings.Join(parts, ",")
}

// typedPipeline is what the app's search box asks the server for each typed
// query: the places offered and the filters read from the words.
func typedPipeline(d *catalog.Dictionary, q string) ([]*catalog.Place, Filters) {
	t := Understand(d, q, catalog.Prefer{}, evalK)
	if t.Filters != nil {
		return t.Places, *t.Filters
	}
	return t.Places, Filters{}
}

const evalK = 8

type classScore struct {
	n, top1, top3, found, zero int
	rr, ndcg                   float64
	intentOK                   int
}

// TestSearchQuality measures the typed search box against the eval set on
// the real India Post directory (BM_PINCODE_DB_URL): Precision@1, Success@3,
// Recall@8, MRR and NDCG@8 per class, the zero-result rate, and the
// irrelevant-result rate for queries that name no place.
func TestSearchQuality(t *testing.T) {
	url := os.Getenv("BM_PINCODE_DB_URL")
	if url == "" {
		t.Skip("BM_PINCODE_DB_URL not set: search quality evaluation skipped")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	loc := catalog.NewLocations(pool)
	if err := loc.Load(ctx); err != nil {
		t.Fatal(err)
	}
	d := loc.Dict()

	relevant := func(c evalCase, p *catalog.Place) bool {
		if c.pinPrefix != "" {
			return p.Kind == "pincode" && strings.HasPrefix(p.Name, c.pinPrefix)
		}
		return slices.ContainsFunc(c.want, func(w string) bool { return strings.HasPrefix(p.ID, w) })
	}
	scores := map[string]*classScore{}
	var order []string
	var misses []string
	negatives, irrelevant := 0, 0
	var took []time.Duration
	for _, c := range evalSet {
		start := time.Now()
		places, filters := typedPipeline(d, c.q)
		took = append(took, time.Since(start))
		if c.none {
			negatives++
			if len(places) > 0 {
				irrelevant++
				misses = append(misses, fmt.Sprintf("%-10s %q offered %s", c.class, c.q, places[0].ID))
			}
			continue
		}
		s := scores[c.class]
		if s == nil {
			s = &classScore{}
			scores[c.class] = s
			order = append(order, c.class)
		}
		s.n++
		if len(places) == 0 {
			s.zero++
		}
		first, dcg, rel := 0, 0.0, 0
		for i, p := range places {
			if !relevant(c, p) {
				continue
			}
			rel++
			if first == 0 {
				first = i + 1
			}
			dcg += 1 / math.Log2(float64(i)+2)
		}
		// A partly typed PIN code is right only when every result starts with it.
		if c.pinPrefix != "" && rel != len(places) {
			first, dcg, rel = 0, 0, 0
		}
		if first > 0 {
			s.found++
			s.rr += 1 / float64(first)
			ideal := 0.0
			for i := range rel {
				ideal += 1 / math.Log2(float64(i)+2)
			}
			s.ndcg += dcg / ideal
		}
		if first == 1 {
			s.top1++
		}
		if first >= 1 && first <= 3 {
			s.top3++
		}
		got := filterText(filters)
		if c.class == "intent" && first == 1 && got == c.filters {
			s.intentOK++
		}
		if first != 1 || (c.class == "intent" && got != c.filters) {
			top := "nothing"
			if len(places) > 0 {
				top = places[0].ID
			}
			misses = append(misses, fmt.Sprintf("%-10s %q: relevant at rank %d, first is %s, filters %q", c.class, c.q, first, top, got))
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\n%-11s %3s  %5s  %5s  %5s  %5s  %5s  %5s\n", "class", "n", "P@1", "S@3", "R@8", "MRR", "NDCG", "zero")
	total := classScore{}
	row := func(name string, s classScore) {
		n := float64(max(s.n, 1))
		fmt.Fprintf(&b, "%-11s %3d  %5.2f  %5.2f  %5.2f  %5.3f  %5.3f  %5.2f\n", name, s.n, float64(s.top1)/n, float64(s.top3)/n,
			float64(s.found)/n, s.rr/n, s.ndcg/n, float64(s.zero)/n)
	}
	for _, name := range order {
		s := *scores[name]
		row(name, s)
		total.n, total.top1, total.top3, total.found, total.zero = total.n+s.n, total.top1+s.top1, total.top3+s.top3, total.found+s.found, total.zero+s.zero
		total.rr, total.ndcg = total.rr+s.rr, total.ndcg+s.ndcg
	}
	row("ALL", total)
	fmt.Fprintf(&b, "intent fully understood (place first and every filter): %d of %d\n", scores["intent"].intentOK, scores["intent"].n)
	fmt.Fprintf(&b, "irrelevant-result rate (queries naming no place that were offered one): %d of %d\n", irrelevant, negatives)
	sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
	fmt.Fprintf(&b, "time per query: p50 %v, p95 %v, max %v\n", took[len(took)/2], took[len(took)*95/100], took[len(took)-1])
	fmt.Fprintf(&b, "not first (%d):\n  %s", len(misses), strings.Join(misses, "\n  "))
	t.Log(b.String())

	// The floor: a change to matching that drops below these has made the
	// search box worse. Measured on 2026-12-20: 0.98, 1.00, 0.985.
	n := float64(total.n)
	if p1, recall, mrr := float64(total.top1)/n, float64(total.found)/n, total.rr/n; p1 < 0.95 || recall < 0.98 || mrr < 0.96 {
		t.Errorf("search quality fell: P@1 %.2f (floor 0.95), Recall@8 %.2f (0.98), MRR %.3f (0.96)", p1, recall, mrr)
	}
	if irrelevant > 0 {
		t.Errorf("%d of %d queries that name no place were offered one", irrelevant, negatives)
	}
	if in := scores["intent"]; in.intentOK < in.n {
		t.Errorf("only %d of %d described searches were fully understood", in.intentOK, in.n)
	}
}
