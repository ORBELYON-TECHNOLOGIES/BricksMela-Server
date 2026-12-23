// Package analytics buffers high-volume counters (listing views and unique
// viewers, search statistics) in memory and writes them in one statement
// every few seconds. A view or a search then costs no database write and no
// lock on a hot row; counts are at most a few seconds behind.
package analytics

import (
	"context"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// maxBuffered forces an early write so memory stays bounded under bursts.
const maxBuffered = 20_000

type view struct {
	listing string
	day     time.Time
	viewer  [16]byte
}

// statKey is the row the counts land on: one per day and place.
type statKey struct {
	day   time.Time
	place string
}

type stat struct {
	city                     string
	searches, zero, filtered int // filtered: zero results with filters applied
}

// Recorder collects counters and flushes them.
type Recorder struct {
	pool *pgxpool.Pool
	// flushing lets one flush write at a time: a Flush that finds the buffer
	// already taken waits for that write to commit, so counts are written
	// when it returns (and two writes never upsert the same rows at once).
	flushing sync.Mutex
	mu       sync.Mutex
	views    []view
	stats    map[statKey]*stat
	usage    map[usageKey]int
	kick     chan struct{}
}

// New returns a Recorder that writes to pool. Nothing is written until Run
// is started or Flush is called.
func New(pool *pgxpool.Pool) *Recorder {
	return &Recorder{pool: pool, stats: map[statKey]*stat{}, kick: make(chan struct{}, 1)}
}

// View counts one listing view by a viewer (an account ID or a hash of the
// app's random install ID; never hardware or advertising IDs).
func (r *Recorder) View(listingID string, day time.Time, viewer [16]byte) {
	r.mu.Lock()
	r.views = append(r.views, view{listingID, day, viewer})
	full := len(r.views) >= maxBuffered
	r.mu.Unlock()
	if full {
		r.wake()
	}
}

// Search counts one search for a place, and whether it found nothing.
func (r *Recorder) Search(day time.Time, placeID, cityID string, zero, filtered bool) {
	r.mu.Lock()
	k := statKey{day, placeID}
	s := r.stats[k]
	if s == nil {
		s = &stat{city: cityID}
		r.stats[k] = s
	}
	s.searches++
	if zero {
		s.zero++
		if filtered {
			s.filtered++
		}
	}
	full := len(r.stats) >= maxBuffered
	r.mu.Unlock()
	if full {
		r.wake()
	}
}

func (r *Recorder) wake() {
	select {
	case r.kick <- struct{}{}:
	default:
	}
}

// Run flushes every interval (and early when the buffer fills) until ctx
// ends, then flushes once more.
func (r *Recorder) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			final, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			r.Flush(final)
			cancel()
			return
		case <-t.C:
		case <-r.kick:
		}
		r.Flush(ctx)
	}
}

// clamp32 keeps a count within the int column (a flush never comes near it).
func clamp32(n int) int32 {
	return int32(min(max(n, 0), math.MaxInt32)) // #nosec G115 -- clamped above
}

// Flush writes everything buffered. A failed write is logged and the counts
// are dropped rather than retried forever (they are statistics, not money).
func (r *Recorder) Flush(ctx context.Context) {
	r.flushing.Lock()
	defer r.flushing.Unlock()
	r.mu.Lock()
	views, stats, usage := r.views, r.stats, r.usage
	r.views, r.stats, r.usage = nil, map[statKey]*stat{}, nil
	r.mu.Unlock()
	if err := r.flushUsage(ctx, usage); err != nil {
		slog.WarnContext(ctx, "provider usage not written", "err", err, "count", len(usage))
	}
	if len(views) > 0 {
		ids := make([]string, len(views))
		days := make([]time.Time, len(views))
		viewers := make([][]byte, len(views))
		for i, v := range views {
			ids[i], days[i] = v.listing, v.day
			viewers[i] = append([]byte(nil), v.viewer[:]...)
		}
		// New unique viewers are those whose row the insert created.
		_, err := r.pool.Exec(ctx, `WITH ev AS (
				SELECT * FROM unnest($1::uuid[], $2::date[], $3::bytea[]) AS e(listing_id, day, viewer)),
			ins AS (
				INSERT INTO analytics.daily_viewers (listing_id, day, viewer)
				SELECT DISTINCT listing_id, day, viewer FROM ev ON CONFLICT DO NOTHING RETURNING listing_id, day),
			v AS (SELECT listing_id, day, count(*) AS n FROM ev GROUP BY 1, 2),
			u AS (SELECT listing_id, day, count(*) AS n FROM ins GROUP BY 1, 2)
			INSERT INTO analytics.daily_stats (listing_id, day, views, unique_viewers)
			SELECT v.listing_id, v.day, v.n, coalesce(u.n, 0) FROM v LEFT JOIN u USING (listing_id, day)
			ON CONFLICT (listing_id, day) DO UPDATE SET views = daily_stats.views + excluded.views,
				unique_viewers = daily_stats.unique_viewers + excluded.unique_viewers`, ids, days, viewers)
		if err != nil {
			slog.WarnContext(ctx, "view counts not written", "err", err, "count", len(views))
		}
	}
	if len(stats) > 0 {
		var days []time.Time
		var places, cities []string
		var searches, zero, filtered []int32
		for k, s := range stats {
			days, places, cities = append(days, k.day), append(places, k.place), append(cities, s.city)
			searches, zero = append(searches, clamp32(s.searches)), append(zero, clamp32(s.zero))
			filtered = append(filtered, clamp32(s.filtered))
		}
		_, err := r.pool.Exec(ctx, `INSERT INTO search.place_stats (day, place_id, city_id, searches, zero_results, zero_filtered)
			SELECT d, p, nullif(c, '')::uuid, s, z, f
			FROM unnest($1::date[], $2::text[], $3::text[], $4::int[], $5::int[], $6::int[]) AS t(d, p, c, s, z, f)
			ON CONFLICT (day, place_id) DO UPDATE SET searches = place_stats.searches + excluded.searches,
				zero_results = place_stats.zero_results + excluded.zero_results,
				zero_filtered = place_stats.zero_filtered + excluded.zero_filtered`, days, places, cities, searches, zero, filtered)
		if err != nil {
			slog.WarnContext(ctx, "search counts not written", "err", err, "count", len(stats))
		}
	}
}
