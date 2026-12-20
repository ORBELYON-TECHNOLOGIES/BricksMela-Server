package app_test

import (
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// TestTypedSearch covers the search box's endpoint (SEARCH-01/12): places
// for what is typed, filters read from describing words, spelling help, PIN
// code rules and the limits on what may be sent.
func TestTypedSearch(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	guest := e.Client("/v1")
	typed := func(q string) *apptest.Response {
		t.Helper()
		return guest.Do(http.MethodGet, "/search/suggest?q="+url.QueryEscape(q), nil, "").Must(t, http.StatusOK)
	}
	first := func(r *apptest.Response) string {
		items, _ := r.Body["items"].([]any)
		if len(items) == 0 {
			return ""
		}
		return items[0].(map[string]any)["id"].(string)
	}

	// A place only: the curated locality leads, with no filters.
	r := typed("salt lake")
	if first(r) != saltLake || r.Body["filters"] != nil || r.Body["didYouMean"] != nil {
		t.Fatalf("a place: %s", r.Raw)
	}
	if cc := r.Header.Get("Cache-Control"); cc != "public, max-age=300" {
		t.Fatalf("the same words mean the same for everyone, so the answer may be cached: %q", cc)
	}
	// A place and a description.
	r = typed("PG for girls near Salt Lake under 8k")
	f, _ := r.Body["filters"].(map[string]any)
	if first(r) != saltLake || f["category"] != "pg" || f["gender"] != "female" || f["rentMaxPaise"] != float64(800000) {
		t.Fatalf("a place and a description: %s", r.Raw)
	}
	// Only a description: no place, the app searches the person's own area.
	r = typed("2 bhk flat")
	f, _ = r.Body["filters"].(map[string]any)
	if items, ok := r.Body["items"].([]any); !ok || len(items) != 0 || f["category"] != "flat" {
		t.Fatalf("only a description: %s", r.Raw)
	}
	// A typing slip is found and named; an older name is found too.
	if r = typed("slat lake"); first(r) != saltLake || r.Body["didYouMean"] != "Salt Lake" {
		t.Fatalf("a typing slip: %s", r.Raw)
	}
	if r = typed("bidhannagar"); !strings.HasPrefix(first(r), "lmk:") || r.Body["didYouMean"] != nil {
		t.Fatalf("an older name: %s", r.Raw)
	}
	// PIN codes: a whole one is itself, a part offers only codes that start
	// with it, a wrong one of similar digits offers nothing.
	if r = typed("700091"); first(r) != "pin:700091" {
		t.Fatalf("a PIN code: %s", r.Raw)
	}
	if r = typed("7000"); first(r) != "pin:700091" {
		t.Fatalf("a partly typed PIN code: %s", r.Raw)
	}
	for _, q := range []string{"700019", "7000910", "000000", "zzzzqqq", ""} {
		if r = typed(q); first(r) != "" {
			t.Fatalf("%q names nothing: %s", q, r.Raw)
		}
	}
	// The search area leads among equals; an unknown one is ignored.
	guest.Do(http.MethodGet, "/search/suggest?q=salt&near="+url.QueryEscape(saltLake), nil, "").Must(t, http.StatusOK)
	guest.Do(http.MethodGet, "/search/suggest?q=salt&near="+url.QueryEscape("'; DROP TABLE x;--"), nil, "").Must(t, http.StatusOK)

	// Limits: 80 characters, and never a server error for odd input.
	if r := guest.Do(http.MethodGet, "/search/suggest?q="+strings.Repeat("x", 81), nil, ""); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("an overlong query: %d %s", r.Status, r.Raw)
	}
	for _, q := range []string{"%", "_", "' OR 1=1 --", "\x00", "कोलकाता", strings.Repeat("9", 80), "under under under 15k"} {
		typed(q)
	}

	// Many people typing at once get the same answer.
	var wg sync.WaitGroup
	wrong := make(chan string, 64)
	for range 16 {
		wg.Go(func() {
			c := e.Client("/v1")
			for range 4 {
				r := c.Do(http.MethodGet, "/search/suggest?q=salt+lake", nil, "")
				if r.Status != http.StatusOK || first(r) != saltLake {
					wrong <- string(r.Raw)
				}
			}
		})
	}
	wg.Wait()
	close(wrong)
	for w := range wrong {
		t.Fatalf("concurrent typing: %s", w)
	}
}
