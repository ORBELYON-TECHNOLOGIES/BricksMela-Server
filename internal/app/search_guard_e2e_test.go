package app_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/providers/messaging"
	"bricksmela/backend/internal/search"
)

// A script on IPv6 is limited as its /64 network (one customer line has a
// whole /64, so any address of it is the same caller). A passed Turnstile
// challenge must lift the block of that network, whichever of its addresses
// passed it: clearing only the one address would leave the line blocked.
func TestChallengeClearsTheIPv6Network(t *testing.T) {
	e := apptest.New(t)
	e.Set(settings.RateScrape, 20)
	// No device ID: a script, limited by its network.
	from := func(ip, method, path, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, e.Server.URL+"/v1"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Client-Version", "1.0.0+1")
		req.Header.Set("CF-Connecting-IP", ip)
		res, err := e.Server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		var out struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &out)
		return res.StatusCode, out.Error.Code
	}
	const (
		first   = "2001:db8:aa:1::10"
		second  = "2001:db8:aa:1:ffff::99" // same /64
		another = "2001:db8:aa:2::10"      // the next /64: someone else
		path    = "/listings/search?placeId=state:west-bengal"
	)
	for i := range 20 {
		if st, code := from(first, http.MethodGet, path, ""); st != http.StatusOK {
			t.Fatalf("request %d: %d %s", i+1, st, code)
		}
	}
	for _, ip := range []string{first, second} {
		if _, code := from(ip, http.MethodGet, path, ""); code != "CHALLENGE_REQUIRED" {
			t.Fatalf("%s after the network used its limit: %s", ip, code)
		}
	}
	if st, code := from(another, http.MethodGet, path, ""); st != http.StatusOK {
		t.Fatalf("the next /64 is blocked too: %d %s", st, code)
	}
	// Passed from the second address: the whole /64 continues.
	e.App.D.Turnstile = &messaging.Turnstile{Secret: "s", Client: &http.Client{Transport: turnstileAnswer(`{"success":true}`)}}
	defer func() { e.App.D.Turnstile = nil }()
	if st, code := from(second, http.MethodPost, "/challenge", `{"token":"cf-token"}`); st != http.StatusNoContent {
		t.Fatalf("challenge: %d %s", st, code)
	}
	for _, ip := range []string{first, second} {
		if st, code := from(ip, http.MethodGet, path, ""); st != http.StatusOK {
			t.Fatalf("%s after the passed challenge: %d %s", ip, st, code)
		}
	}
}

// The listing sitemap in pages (WEB-02): every Live listing is on exactly
// one page, in ID order, the page after the last is not found, and the index
// counts them.
func TestListingSitemapPages(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	const total = search.SitemapPageSize + 250
	seedListings(t, e, total)
	guest := e.Client("/v1")
	idx := guest.Do(http.MethodGet, "/public/sitemap", nil, "").Must(t, http.StatusOK)
	if idx.Body["total"].(float64) != total || idx.Body["pages"].(float64) != 2 {
		t.Fatalf("index: %s", idx.Raw)
	}
	// The totals are reused for a minute: the second answer is the same one.
	if again := guest.Do(http.MethodGet, "/public/sitemap", nil, "").Must(t, http.StatusOK); string(again.Raw) != string(idx.Raw) {
		t.Fatalf("index changed between two reads:\n%s\n%s", idx.Raw, again.Raw)
	}
	seen := map[string]bool{}
	last := ""
	sizes := []int{}
	for _, page := range []string{"1", "2"} {
		items := guest.Do(http.MethodGet, "/public/sitemap/"+page, nil, "").Must(t, http.StatusOK).Body["items"].([]any)
		sizes = append(sizes, len(items))
		for _, it := range items {
			id := it.(map[string]any)["id"].(string)
			if seen[id] {
				t.Fatalf("listing %s is on two pages", id)
			}
			if id <= last {
				t.Fatalf("page %s is not in ID order: %s after %s", page, id, last)
			}
			seen[id], last = true, id
		}
	}
	if sizes[0] != search.SitemapPageSize || sizes[1] != 250 || len(seen) != total {
		t.Fatalf("page sizes %v, %d listings in all, want %d and 250", sizes, len(seen), search.SitemapPageSize)
	}
	var live int
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM search.listing_search`).Scan(&live); err != nil || live != total {
		t.Fatalf("live listings: %d %v", live, err)
	}
	if r := guest.Do(http.MethodGet, "/public/sitemap/3", nil, ""); r.Status != http.StatusNotFound {
		t.Fatalf("the page after the last: %d", r.Status)
	}
}
