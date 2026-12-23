package app_test

import (
	"bytes"
	"context"
	"regexp"
	"strconv"
	"testing"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/platform/config"
)

// TestPoolAndQueueGauges covers OBS-01 and OBS-03: the metrics carry the
// database pool and the job queue, so a pool that is too small, a queue that
// is not being worked and jobs given up after their last attempt can each
// raise an alert.
func TestPoolAndQueueGauges(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	var before float64
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT count(*)::float8 FROM river_job WHERE state = 'available' AND scheduled_at <= now()`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"01936b2f-0000-7000-8000-00000000bbb1", "01936b2f-0000-7000-8000-00000000bbb2"} {
		if err := e.App.D.Jobs.Insert(ctx, listing.CoverSyncArgs{ListingID: id}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// One job that failed every attempt.
	if _, err := e.App.D.Pool.Exec(ctx, `UPDATE river_job SET state = 'discarded', finalized_at = now()
		WHERE id = (SELECT max(id) FROM river_job WHERE kind = 'listing.coverSync')`); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	e.App.Metrics.Write(&out)
	value := func(name string) float64 {
		t.Helper()
		m := regexp.MustCompile(`(?m)^` + name + ` (\S+)$`).FindStringSubmatch(out.String())
		if m == nil {
			t.Fatalf("%s is not in the metrics:\n%s", name, out.String())
		}
		v, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			t.Fatalf("%s = %q", name, m[1])
		}
		return v
	}
	// The tests connect as the owner of the schema: flagged, as it would be
	// in production. And the build is named.
	if v := value("bm_db_role_privileged"); v != 1 {
		t.Fatalf("bm_db_role_privileged = %v for the owner's connection", v)
	}
	if v := value(`bm_build_info\{version="` + regexp.QuoteMeta(config.BuildVersion()) + `"\}`); v != 1 {
		t.Fatalf("bm_build_info = %v", v)
	}
	if v := value("bm_db_pool_connections_max"); v < 1 {
		t.Fatalf("pool size: %v", v)
	}
	for _, name := range []string{"bm_db_pool_connections_in_use", "bm_db_pool_connections_idle", "bm_db_pool_waits_total",
		"bm_db_pool_wait_seconds_total", "bm_db_pool_waits_cancelled_total", "bm_jobs_running", "bm_jobs_retrying",
		"bm_jobs_oldest_waiting_seconds", "bm_go_goroutines"} {
		if v := value(name); v < 0 {
			t.Fatalf("%s = %v", name, v)
		}
	}
	if got := value("bm_jobs_waiting"); got != before+1 {
		t.Fatalf("waiting jobs: %v, want %v", got, before+1)
	}
	if got := value("bm_jobs_discarded"); got != 1 {
		t.Fatalf("discarded jobs: %v, want 1", got)
	}
}
