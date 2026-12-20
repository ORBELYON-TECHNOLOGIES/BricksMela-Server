package app_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/apptest"
)

// TestDatabaseConnectionsDropped (STAB, AVAIL): every connection the API holds
// is cut, as in a database restart or a failover. The API needs no restart:
// requests keep working, and readiness reports the database again.
func TestDatabaseConnectionsDropped(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	guest := e.Client("/v1")
	city := "/listings/search?placeId=city:01936b2f-0000-7000-8000-00000000c001"
	guest.Do(http.MethodGet, city, nil, "").Must(t, http.StatusOK)
	ctx := context.Background()

	// Cut every pooled connection from a separate connection, as a database
	// restart would: the pool does not see it happen.
	admin, err := pgx.ConnectConfig(ctx, e.App.D.Pool.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	var cut int
	if err := admin.QueryRow(ctx, `SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid()`).Scan(&cut); err != nil {
		t.Fatal(err)
	}
	_ = admin.Close(ctx)
	t.Logf("%d database connections cut", cut)

	// Right after the cut a request may meet a dead connection: it is told
	// to retry (503, Retry-After), never a 500, and the pool is reset at once,
	// so only the first few fail and every later request works.
	var results []int
	for range 30 {
		for _, path := range []string{city, "/listings/" + id, "/locations/pincodes/700091"} {
			r := guest.Do(http.MethodGet, path, nil, "")
			if r.Status != http.StatusOK && (r.Status != http.StatusServiceUnavailable || r.Header.Get("Retry-After") == "") {
				t.Fatalf("%s after the cut: %d %s, want success or 503 with Retry-After", path, r.Status, r.Raw)
			}
			results = append(results, r.Status)
		}
		time.Sleep(5 * time.Millisecond)
	}
	failed := 0
	for _, s := range results {
		if s != http.StatusOK {
			failed++
		}
	}
	if failed > 8 {
		t.Fatalf("%d of %d requests failed after the cut; at most one per pooled connection (8) may", failed, len(results))
	}
	for i, s := range results[len(results)-60:] {
		if s != http.StatusOK {
			t.Fatalf("request %d of the last 60 failed (%d): the API did not recover", i, s)
		}
	}
	t.Logf("%d of %d requests asked to retry right after the cut; all later ones succeeded", failed, len(results))
	r, err := http.Get(e.Server.URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusNoContent {
		t.Fatalf("readiness after the cut: %d", r.StatusCode)
	}
}
