package search

import (
	"context"
	"runtime"
	"testing"
	"time"

	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/internal/testsupport"
)

// A busy database must not collect one waiting goroutine per signed-in
// search: once every slot is taken, remember returns without starting one.
func TestRememberIsBounded(t *testing.T) {
	for range cap(recentSlots) {
		recentSlots <- struct{}{}
	}
	defer func() {
		for range cap(recentSlots) {
			<-recentSlots
		}
	}()
	before := runtime.NumGoroutine()
	s := &Service{} // no database: a started write would crash the test
	q := &Query{PlaceID: "city:x", Place: &catalog.Place{ID: "city:x", Name: "X"}}
	for range 500 {
		s.remember(context.Background(), "user", q)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutines grew from %d to %d with every slot taken", before, after)
	}
	if len(recentSlots) != cap(recentSlots) {
		t.Fatalf("slots: %d of %d", len(recentSlots), cap(recentSlots))
	}
}

// A change made while Redis is away must still end the older ranked pages:
// the version bump is tried again once Redis is back, and nothing is left
// waiting afterwards.
func TestVersionBumpIsRetriedAfterOutage(t *testing.T) {
	old := bumpRetryDelays
	// Longer than the store's own two-second pause after an outage.
	bumpRetryDelays = []time.Duration{2200 * time.Millisecond, 300 * time.Millisecond}
	defer func() { bumpRetryDelays = old }()

	ctx := context.Background()
	store, redis := testsupport.Redis(t, time.Now)
	city := "01936b2f-0000-7000-8000-00000000c001"
	keys := []string{versionKey(city), versionKey("")}

	// Redis up: bumped at once, nothing kept.
	ch := &Changes{}
	ch.touch(city)
	ch.Publish(ctx, store)
	if v, err := store.Versions(ctx, keys...); err != nil || v[0] != 1 || v[1] != 1 {
		t.Fatalf("versions with Redis up: %v %v", v, err)
	}
	if pendingFor(store) != 0 {
		t.Fatal("a bump is pending although Redis took it")
	}

	// Redis away: two changes, of the same city. Kept once per key.
	redis.Close()
	ch.Publish(ctx, store)
	ch.Publish(ctx, store)
	if n := pendingFor(store); n != 2 {
		t.Fatalf("pending bumps during the outage: %d, want 2 (the city and all cities)", n)
	}

	// Redis back: the bumps go through without another change arriving.
	if err := redis.Restart(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		v, err := store.Versions(ctx, keys...)
		if err == nil && v[0] == 2 && v[1] == 2 && pendingFor(store) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after Redis came back: versions %v, err %v, pending %d", v, err, pendingFor(store))
		}
		time.Sleep(100 * time.Millisecond)
	}
	lateBumps.mu.Lock()
	_, left := lateBumps.stores[store]
	lateBumps.mu.Unlock()
	if left {
		t.Fatal("the retry is still registered after every bump went through")
	}
}

func pendingFor(store *kv.Store) int {
	lateBumps.mu.Lock()
	defer lateBumps.mu.Unlock()
	if p := lateBumps.stores[store]; p != nil {
		return len(p.keys)
	}
	return 0
}
