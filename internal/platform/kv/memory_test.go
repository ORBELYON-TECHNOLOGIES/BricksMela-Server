package kv

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// TestCachesStopAboveTheCeiling covers the one Redis shared by the keys the
// service needs and by caches: above 60% of its memory limit a cache is not
// written, the keys that matter still are, and caching starts again when
// there is room.
func TestCachesStopAboveTheCeiling(t *testing.T) {
	ctx := context.Background()
	m := miniredis.RunT(t)
	store := New(redis.NewClient(&redis.Options{Addr: m.Addr()}), time.Now)
	report := "# Memory\r\nused_memory:104857600\r\nused_memory_human:100.00M\r\nmaxmemory:536870912\r\n"
	var fail error
	store.memory = func(context.Context) (string, error) { return report, fail }
	recheck := func() { store.nextCheck.Store(0) }
	stored := func(key string) bool {
		t.Helper()
		_, ok, err := store.Get(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}

	if err := store.SetCache(ctx, "cache:roomy", []byte("x"), time.Minute); err != nil || !stored("cache:roomy") {
		t.Fatalf("a cache write at 100 MB of 512 MB was not stored (%v)", err)
	}
	report = "used_memory:375809638\r\nmaxmemory:536870912\r\n" // 70%
	recheck()
	if err := store.SetCache(ctx, "cache:tight", []byte("x"), time.Minute); err != nil || stored("cache:tight") {
		t.Fatalf("a cache write at 70%% of the limit was stored (%v)", err)
	}
	if err := store.Set(ctx, "limit:kept", []byte("x"), time.Minute); err != nil || !stored("limit:kept") {
		t.Fatalf("a key the service needs was not stored at 70%% (%v)", err)
	}
	// The report is read again only after a while: the answer is kept.
	report = "used_memory:1048576\r\nmaxmemory:536870912\r\n"
	if _ = store.SetCache(ctx, "cache:soon", []byte("x"), time.Minute); stored("cache:soon") {
		t.Fatal("the memory report was read again at once")
	}
	recheck()
	if _ = store.SetCache(ctx, "cache:again", []byte("x"), time.Minute); !stored("cache:again") {
		t.Fatal("caching did not start again when there was room")
	}
	// No limit, or no report: caches are written.
	report = "used_memory:375809638\r\nmaxmemory:0\r\n"
	recheck()
	if _ = store.SetCache(ctx, "cache:nolimit", []byte("x"), time.Minute); !stored("cache:nolimit") {
		t.Fatal("a Redis without a memory limit was treated as full")
	}
	fail = errors.New("no report")
	recheck()
	if _ = store.SetCache(ctx, "cache:noreport", []byte("x"), time.Minute); !stored("cache:noreport") {
		t.Fatal("a missing memory report stopped the cache")
	}
	// The real command against a server that does not give the report.
	store.memory = nil
	recheck()
	if _ = store.SetCache(ctx, "cache:real", []byte("x"), time.Minute); !stored("cache:real") {
		t.Fatal("a server without a memory report stopped the cache")
	}
}
