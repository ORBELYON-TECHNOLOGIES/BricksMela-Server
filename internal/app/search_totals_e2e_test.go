package app_test

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
)

// TestSearchTotals covers SEARCH-07 and BR-34 in the counts: the result total
// and the filter sheet's live count agree; a confirmed duplicate group counts
// once, as it is shown; the count is exact up to 1,000 and 1,001 means "more
// than 1,000" (exactly 1,000 is not "1,000+").
func TestSearchTotals(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	e.Set(settings.RateScrape, 1000)
	ctx := context.Background()
	city := "/listings/search?placeId=city:01936b2f-0000-7000-8000-00000000c001"
	count := "/listings/search/count?placeId=city:01936b2f-0000-7000-8000-00000000c001"
	insert := func(n int, group string) {
		t.Helper()
		var g any
		if group != "" {
			g = group
		}
		if _, err := e.App.D.Pool.Exec(ctx, `INSERT INTO search.listing_search (listing_id, publisher_id, publisher_role, category,
				city_id, city, pincode, location, location_exact, keywords, rent_paise, published_at, updated_at, duplicate_group, card)
			SELECT gen_random_uuid(), gen_random_uuid(), 'owner', 'flat', '01936b2f-0000-7000-8000-00000000c001', 'Kolkata', '700091',
				ST_SetSRID(ST_MakePoint(88.41, 22.58), 4326)::geography, false, 'k', 1500000, now(), now(), $2::uuid, '{"name": "x"}'
			FROM generate_series(1, $1)`, n, g); err != nil {
			t.Fatal(err)
		}
	}
	web := e.Client("/v1")
	totals := func() (int, int, int) {
		t.Helper()
		r := web.Do(http.MethodGet, city, nil, "").Must(t, http.StatusOK)
		c := web.Do(http.MethodGet, count, nil, "").Must(t, http.StatusOK)
		return int(r.Body["total"].(float64)), int(c.Body["total"].(float64)), len(r.Body["items"].([]any))
	}
	bump := func() { // listings were written straight to search: start new snapshots
		_, _ = e.App.D.KV.Incr(ctx, "search:v:all")
	}

	// 25 listings, 4 of them one confirmed duplicate: 22 homes.
	insert(21, "")
	insert(4, "00000000-0000-4000-8000-000000000001")
	bump()
	if total, live, _ := totals(); total != 22 || live != 22 {
		t.Fatalf("with a duplicate group: total %d, live count %d, want 22 and 22", total, live)
	}

	// The live count builds the snapshot the search then reads: a listing
	// written straight to search (no new version) is in neither.
	newest := "&sort=newest"
	if n := int(web.Do(http.MethodGet, count+newest, nil, "").Must(t, http.StatusOK).Body["total"].(float64)); n != 22 {
		t.Fatalf("count sorted newest: %d, want 22", n)
	}
	insert(1, "")
	if n := int(web.Do(http.MethodGet, city+newest, nil, "").Must(t, http.StatusOK).Body["total"].(float64)); n != 22 {
		t.Fatalf("search after the count: %d, want the count's snapshot (22)", n)
	}
	bump()
	if total, live, _ := totals(); total != 23 || live != 23 {
		t.Fatalf("after a new version: total %d, live count %d, want 23 and 23", total, live)
	}

	// A burst of identical searches while no snapshot exists shares one
	// ranking: every request gets the same full answer.
	bump()
	var wg sync.WaitGroup
	totals32 := make([]int, 32)
	for i := range totals32 {
		wg.Go(func() {
			r := web.Do(http.MethodGet, city+"&sort=oldest", nil, "")
			if r.Status == http.StatusOK {
				totals32[i] = int(r.Body["total"].(float64))
			}
		})
	}
	wg.Wait()
	for i, n := range totals32 {
		if n != 23 {
			t.Fatalf("burst request %d: total %d, want 23", i, n)
		}
	}

	// Exactly 1,000 homes is 1,000, not "more than 1,000".
	insert(977, "")
	bump()
	if total, live, _ := totals(); total != 1000 || live != 1000 {
		t.Fatalf("exactly 1,000: total %d, live count %d", total, live)
	}
	// One more: 1,001 means "more than 1,000"; pages still hold 20.
	insert(1, "")
	bump()
	total, live, page := totals()
	if total != 1001 || live != 1001 || page != 20 {
		t.Fatalf("more than 1,000: total %d, live count %d, page %d", total, live, page)
	}
}
