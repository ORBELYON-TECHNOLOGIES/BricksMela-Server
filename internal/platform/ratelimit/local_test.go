package ratelimit

import (
	"strconv"
	"testing"
	"time"
)

func TestLocal(t *testing.T) {
	now := time.Date(2026, 11, 23, 10, 0, 10, 0, time.UTC)
	l := NewLocal(time.Minute, func() time.Time { return now })
	for i := 0; i < 3; i++ {
		if ok, _ := l.Allow("a", 3); !ok {
			t.Fatalf("event %d refused", i)
		}
	}
	ok, wait := l.Allow("a", 3)
	if ok || wait != 50*time.Second {
		t.Fatalf("over the limit: %v %v", ok, wait)
	}
	if ok, _ := l.Allow("b", 3); !ok {
		t.Fatal("keys must be counted apart")
	}
	now = now.Add(time.Minute)
	if ok, _ := l.Allow("a", 3); !ok {
		t.Fatal("a new window must reset the count")
	}
	// A flood of distinct keys cannot grow memory without bound.
	for i := 0; i < maxKeys; i++ {
		l.counts["k"+strconv.Itoa(i)] = 1
	}
	if ok, _ := l.Allow("new-key", 3); ok {
		t.Fatal("a full table must refuse new keys")
	}
	if ok, _ := l.Allow("a", 3); !ok {
		t.Fatal("known keys keep working while the table is full")
	}
}

func BenchmarkLocal(b *testing.B) {
	l := NewLocal(time.Minute, time.Now)
	for b.Loop() {
		l.Allow("d:device-1", 1<<30)
	}
}
