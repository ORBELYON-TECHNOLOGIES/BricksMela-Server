package analytics

import (
	"context"
	"testing"
	"time"

	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/testsupport"
)

func TestRecorderFlush(t *testing.T) {
	pool := testsupport.DB(t)
	ctx := context.Background()
	r := New(pool)
	day := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	listing := ids.New()
	a, b := [16]byte{1}, [16]byte{2}

	r.View(listing, day, a)
	r.View(listing, day, a)
	r.View(listing, day, b)
	r.Search(day, "city:x", "", false, false)
	r.Search(day, "city:x", "", true, true) // nothing found, with filters
	r.Search(day, "city:x", "", true, false)
	r.Flush(ctx)
	// The same viewer again in a later batch is not a new unique viewer.
	r.View(listing, day, a)
	r.Search(day, "city:x", "", false, true) // found: never counted as filtered
	r.Flush(ctx)
	r.Flush(ctx) // nothing buffered: no-op

	var views, unique int
	if err := pool.QueryRow(ctx, `SELECT views, unique_viewers FROM analytics.daily_stats WHERE listing_id = $1 AND day = $2`,
		listing, day).Scan(&views, &unique); err != nil {
		t.Fatal(err)
	}
	if views != 4 || unique != 2 {
		t.Errorf("views %d unique %d, want 4 and 2", views, unique)
	}
	var searches, zero, filtered int
	if err := pool.QueryRow(ctx, `SELECT searches, zero_results, zero_filtered FROM search.place_stats WHERE place_id = 'city:x' AND day = $1`,
		day).Scan(&searches, &zero, &filtered); err != nil {
		t.Fatal(err)
	}
	if searches != 4 || zero != 2 || filtered != 1 {
		t.Errorf("searches %d zero %d filtered %d, want 4, 2 and 1", searches, zero, filtered)
	}
}

func TestRecorderRunFlushesOnStop(t *testing.T) {
	pool := testsupport.DB(t)
	r := New(pool)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx, time.Hour); close(done) }()
	r.Search(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), "loc:y", "", false, false)
	cancel()
	<-done
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT searches FROM search.place_stats WHERE place_id = 'loc:y'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("final flush on stop: %d %v", n, err)
	}
}
