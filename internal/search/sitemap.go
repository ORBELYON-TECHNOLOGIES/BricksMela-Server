package search

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/httpx"
)

// SitemapPageSize keeps each listings sitemap under Google's 50,000 URLs.
const SitemapPageSize = 45_000

// sitemapCache lets the website's edge serve sitemaps for an hour; a listing
// that leaves Live drops out at the next refresh (WEB-02).
const sitemapCache = "public, max-age=3600, s-maxage=3600"

// sitemapPerMinute: the website's edge asks about once an hour; anything
// much more is someone walking the listing IDs.
const sitemapPerMinute = 30

// handleSitemapIndex answers how many listing sitemap pages exist. Only
// listing IDs are listed, the same IDs as the public share pages, nothing
// of the listing itself.
func (s *Service) handleSitemapIndex(w http.ResponseWriter, r *http.Request) error {
	if err := s.d.LimitLocal(r.Context(), "sitemap", sitemapPerMinute); err != nil {
		return err
	}
	total, last, err := s.sitemapTotals(r.Context())
	if err != nil {
		return err
	}
	pages := max(1, (total+SitemapPageSize-1)/SitemapPageSize)
	w.Header().Set("Cache-Control", sitemapCache)
	return httpx.OK(w, map[string]any{"total": total, "pageSize": SitemapPageSize, "pages": pages, "lastModified": last})
}

// sitemapIndexFresh is how long one instance reuses the sitemap totals.
// Counting them reads every search row (56 ms at 1 lakh listings, growing
// with the table), and the edge keeps the answer for an hour anyway.
const sitemapIndexFresh = time.Minute

// sitemapMemo is the last totals read. The figures are public and the same
// for every caller.
type sitemapMemo struct {
	mu    sync.Mutex
	at    time.Time
	known bool
	total int
	last  *time.Time
}

func (s *Service) sitemapTotals(ctx context.Context) (int, *time.Time, error) {
	m := &s.sitemap
	// One caller counts; the others wait for its answer instead of counting too.
	m.mu.Lock()
	defer m.mu.Unlock()
	now := s.d.Now()
	if m.known && now.Sub(m.at) < sitemapIndexFresh && !now.Before(m.at) {
		return m.total, m.last, nil
	}
	var total int
	var last *time.Time
	if err := s.d.Pool.QueryRow(ctx, `SELECT count(*), max(updated_at) FROM search.listing_search`).Scan(&total, &last); err != nil {
		return 0, nil, err
	}
	m.at, m.known, m.total, m.last = now, true, total, last
	return total, last, nil
}

// handleSitemapPage lists one page of Live listings: ID and last change.
func (s *Service) handleSitemapPage(w http.ResponseWriter, r *http.Request) error {
	if err := s.d.LimitLocal(r.Context(), "sitemap", sitemapPerMinute); err != nil {
		return err
	}
	page, err := strconv.Atoi(chi.URLParam(r, "page"))
	if err != nil || page < 1 || page > 1000 {
		return apperr.New(apperr.NotFound)
	}
	// The page starts at the listing found by walking the primary key alone
	// (IDs only, no rows); OFFSET on the rows themselves read and threw away
	// every row of the pages before (125 ms against 53 ms for the last page
	// at 1 lakh listings). Past the last listing the start is NULL: no rows.
	rows, err := s.d.Pool.Query(r.Context(), `SELECT listing_id::text, updated_at FROM search.listing_search
		WHERE listing_id >= (SELECT listing_id FROM search.listing_search ORDER BY listing_id OFFSET $2 LIMIT 1)
		ORDER BY listing_id LIMIT $1`, SitemapPageSize, (page-1)*SitemapPageSize)
	if err != nil {
		return err
	}
	defer rows.Close()
	type entry struct {
		ID        string    `json:"id"`
		UpdatedAt time.Time `json:"updatedAt"`
	}
	items := []entry{}
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.ID, &e.UpdatedAt); err != nil {
			return err
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(items) == 0 && page > 1 {
		return apperr.New(apperr.NotFound)
	}
	w.Header().Set("Cache-Control", sitemapCache)
	return httpx.OK(w, map[string]any{"items": items})
}
