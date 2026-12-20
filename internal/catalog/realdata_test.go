package catalog

import (
	"context"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/platform/db"
)

// TestRealPincodeDirectory runs against a database holding the real India
// Post directory (BM_PINCODE_DB_URL), imported with `migrate import-pincodes`.
func TestRealPincodeDirectory(t *testing.T) {
	url := os.Getenv("BM_PINCODE_DB_URL")
	if url == "" {
		t.Skip("BM_PINCODE_DB_URL not set: real directory test skipped")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	l := NewLocations(pool)
	start := time.Now()
	if err := l.Load(ctx); err != nil {
		t.Fatal(err)
	}
	loaded := time.Since(start)
	var after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&after)
	d := l.Dict()
	t.Logf("dictionary: %d places, loaded in %v, about %.1f MB", d.Size(), loaded.Round(time.Millisecond),
		float64(after.HeapAlloc-before.HeapAlloc)/(1<<20))
	kinds := map[string]int{}
	for _, p := range d.places {
		kinds[p.Kind]++
	}
	t.Logf("by kind: %v", kinds)
	if kinds["pincode"] < 19000 || kinds["area"] < 100000 || kinds["district"] < 600 {
		t.Fatalf("expected about 19,586 PIN codes, 1.5 lakh areas and 750 districts: %v", kinds)
	}

	// Well-known places are found by name from the India Post data alone,
	// typos included.
	for q, want := range map[string]string{
		"koramangala": "560", "koramangla": "560", "connaught place": "110", "baguiati": "700",
		"andheri": "400", "whitefield": "560", "banjara hills": "500", "jadavpur": "700",
	} {
		got := d.Suggest(q, "", 8)
		if len(got) == 0 || got[0].Pincode == nil || !strings.HasPrefix(*got[0].Pincode, want) {
			t.Errorf("%q: %v", q, got)
		}
	}
	// Old names such as "Bangalore" come from staff aliases (curation).
	for q, state := range map[string]string{"bengaluru": "Karnataka", "pune": "Maharashtra", "kolkata": "West Bengal"} {
		found := false
		for _, p := range d.Suggest(q, "", 8) {
			found = found || p.Kind == "district" && strings.EqualFold(p.State, state)
		}
		if !found {
			t.Errorf("district %q in %s not offered: %v", q, state, d.Suggest(q, "", 8))
		}
	}

	// A PIN code goes straight to itself, centred in the right place.
	for pin, want := range map[string][2]float64{"110001": {28.63, 77.22}, "700091": {22.58, 88.42}, "560034": {12.93, 77.62}} {
		got := d.Suggest(pin, "", 8)
		if len(got) == 0 || got[0].ID != "pin:"+pin {
			t.Errorf("PIN %s: %v", pin, got)
			continue
		}
		if dl, dg := got[0].Lat-want[0], got[0].Lng-want[1]; dl*dl+dg*dg > 0.1*0.1 {
			t.Errorf("PIN %s centred at %.3f,%.3f, expected near %.2f,%.2f", pin, got[0].Lat, got[0].Lng, want[0], want[1])
		}
	}
	// Resolving a listing's PIN code places it, with its city from the district.
	if loc, ok := d.Resolve("110001", "Connaught Place"); !ok || loc.Lat == 0 {
		t.Errorf("resolve 110001: %+v %v", loc, ok)
	}

	// Speed on the full directory: every keystroke of a PIN code.
	var times []time.Duration
	typed := []string{"7", "70", "700", "7000", "70009", "700091", "1100", "560034"}
	for _, word := range []string{"koramangala", "salt lake", "andheri east", "whitefield", "ba", "s"} {
		for i := 1; i <= len(word); i++ {
			typed = append(typed, word[:i]) // every keystroke
		}
	}
	for i := 0; i < 4000; i++ {
		q := typed[i%len(typed)]
		s := time.Now()
		d.Suggest(q, "", 8)
		times = append(times, time.Since(s))
	}
	sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
	t.Logf("suggestions on the full directory: p50 %v p95 %v p99 %v", times[len(times)/2], times[len(times)*95/100], times[len(times)*99/100])
	if times[len(times)*95/100] > 3*time.Millisecond || times[len(times)*99/100] > 5*time.Millisecond {
		t.Errorf("over the targets (p95 3 ms, p99 5 ms): p95 %v p99 %v", times[len(times)*95/100], times[len(times)*99/100])
	}
}

// BenchmarkSuggestReal times one keystroke's suggestions on the real
// directory (BM_PINCODE_DB_URL), by kind of query.
func BenchmarkSuggestReal(b *testing.B) {
	url := os.Getenv("BM_PINCODE_DB_URL")
	if url == "" {
		b.Skip("BM_PINCODE_DB_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Open(ctx, url, 4)
	if err != nil {
		b.Fatal(err)
	}
	defer pool.Close()
	l := NewLocations(pool)
	if err := l.Load(ctx); err != nil {
		b.Fatal(err)
	}
	d := l.Dict()
	for _, q := range []string{"s", "ko", "kor", "koram", "koramangala", "koramangla", "nagar", "salt lake", "new town kolkata",
		"anna nagar chennai", "sector 62 noida", "calcutta", "banglore", "कोलकाता", "7212", "721211", "koramangala 560034", "zzzzqqq"} {
		b.Run(q, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				d.Suggest(q, "", 8)
			}
		})
	}
}
