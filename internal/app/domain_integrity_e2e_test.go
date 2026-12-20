package app_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/platform/db"
)

// TestAfterCommit covers db.AfterCommit: work registered in a transaction
// runs once the commit has succeeded, in order, and never for a transaction
// that is rolled back.
func TestAfterCommit(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	pool := e.App.D.Pool
	if _, err := pool.Exec(ctx, `CREATE TABLE public.after_commit_probe (n int)`); err != nil {
		t.Fatal(err)
	}
	committed := func() int {
		t.Helper()
		var n int
		// Another connection: it sees only what is committed.
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM public.after_commit_probe`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	var seen []int
	err := db.Tx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO public.after_commit_probe VALUES (1)`); err != nil {
			return err
		}
		db.AfterCommit(tx, func() { seen = append(seen, committed()) })
		db.AfterCommit(tx, func() { seen = append(seen, 10+committed()) })
		if len(seen) != 0 || committed() != 0 {
			t.Fatalf("ran before the commit: %v, %d rows visible", seen, committed())
		}
		return nil
	})
	if err != nil || len(seen) != 2 || seen[0] != 1 || seen[1] != 11 {
		t.Fatalf("after commit: %v %v, want the two hooks in order, each seeing the committed row", seen, err)
	}
	ran := false
	err = db.Tx(ctx, pool, func(tx pgx.Tx) error {
		db.AfterCommit(tx, func() { ran = true })
		return errors.New("rolled back")
	})
	if err == nil || ran {
		t.Fatalf("a rolled-back transaction ran its after-commit work: %v %v", err, ran)
	}
	// A transaction that db.Tx did not start has no commit to wait for.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	db.AfterCommit(tx, func() { ran = true })
	_ = tx.Rollback(ctx)
	if !ran {
		t.Fatal("work for a plain transaction was dropped")
	}
}

// TestSearchVersionBumpsAfterCommit covers the search cache (section 22.2):
// a change made inside a caller's transaction bumps the cache version only
// once that transaction has committed. Bumped earlier, a search arriving in
// the gap would store the old rows under the new version and serve them
// until the page expires.
func TestSearchVersionBumpsAfterCommit(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	ctx := context.Background()
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	uid := userID(t, e, "owner@example.com")
	version := func() int64 {
		t.Helper()
		v, err := e.App.D.KV.Versions(ctx, "search:v:all")
		if err != nil {
			t.Fatal(err)
		}
		return v[0]
	}
	before := version()
	var inside int64
	if err := db.Tx(ctx, e.App.D.Pool, func(tx pgx.Tx) error {
		if err := e.App.Listings.SuspendPublisher(ctx, tx, uid); err != nil {
			return err
		}
		inside = version()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if inside != before {
		t.Fatalf("the cache version moved from %d to %d before the commit", before, inside)
	}
	after := version()
	if after <= before {
		t.Fatalf("the cache version did not move after the commit: %d", after)
	}
	e.Client("/v1").Do(http.MethodGet, "/listings/"+id, nil, "").Must(t, http.StatusNotFound)
	// A change that is rolled back leaves the cache as it is.
	_ = db.Tx(ctx, e.App.D.Pool, func(tx pgx.Tx) error {
		if err := e.App.Listings.RestorePublisher(ctx, tx, uid); err != nil {
			return err
		}
		return errors.New("rolled back")
	})
	if got := version(); got != after {
		t.Fatalf("a rolled-back change moved the cache version from %d to %d", after, got)
	}
}

// TestReportsArrivingTogetherAreAllCounted covers REPORT-01 under load: the
// reports that take an item to the threshold arrive at the same moment, and
// the item is still hidden.
func TestReportsArrivingTogetherAreAllCounted(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	owner := signUp(t, e, "owner", "owner@example.com", "Sunil Ghosh")
	id := publishListing(t, e, owner, "Sunil Ghosh")
	reporters := []*apptest.Client{
		signUp(t, e, "tenant", "r1@example.com", "Asha Roy"),
		signUp(t, e, "tenant", "r2@example.com", "Bina Das"),
		signUp(t, e, "tenant", "r3@example.com", "Chandan Pal"),
	}
	codes := make([]int, len(reporters))
	var wg sync.WaitGroup
	for i, c := range reporters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = c.Do(http.MethodPost, "/reports", map[string]string{"target": "listing", "targetId": id, "reason": "fake"}, "").Status
		}()
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusNoContent {
			t.Fatalf("report %d: %d", i+1, code)
		}
	}
	var status string
	var underReview int
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT (SELECT status FROM listing.listings WHERE id = $1),
		(SELECT count(*) FROM engagement.reports WHERE target_id = $1 AND status = 'underReview')`, id).Scan(&status, &underReview); err != nil {
		t.Fatal(err)
	}
	if status != "suspended" || underReview != 3 {
		t.Fatalf("after three reports at once the listing is %s with %d reports under review", status, underReview)
	}
}

// TestCoverSyncIsNeverDropped covers MEDIA-06: every status change queues its
// own cover check, also when one for the same listing was queued a moment ago.
func TestCoverSyncIsNeverDropped(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	const id = "01936b2f-0000-7000-8000-00000000aaaa"
	before := e.Jobs("listing.coverSync")
	for range 3 {
		if err := e.App.D.Jobs.Insert(ctx, listing.CoverSyncArgs{ListingID: id}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.Jobs("listing.coverSync") - before; got != 3 {
		t.Fatalf("%d of 3 cover checks were queued", got)
	}
	e.RunJobs("listing.coverSync") // an unknown listing is nothing to do
}
