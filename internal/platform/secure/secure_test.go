package secure

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPasswordHashing covers AUTH-02: a hash checks its own password only,
// many sign-ins at once all get the right answer through the bounded hasher,
// and a stored hash that asks for absurd memory or time is refused, not run.
func TestPasswordHashing(t *testing.T) {
	ctx := context.Background()
	check := func(hash, password string) bool {
		t.Helper()
		ok, err := CheckPassword(ctx, hash, password)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	hash, err := HashPassword(ctx, "Saffron-Harbour-91")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("hash parameters: %s", hash)
	}
	if !check(hash, "Saffron-Harbour-91") || check(hash, "Saffron-Harbour-92") || check("", "Saffron-Harbour-91") {
		t.Fatal("password check gave the wrong answer")
	}
	if cap(argonSlots) < 2 {
		t.Fatalf("hasher slots: %d", cap(argonSlots))
	}

	// More callers than slots: each waits its turn and is answered.
	const callers = 12
	var wg sync.WaitGroup
	results := make([]bool, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			password, want := "Saffron-Harbour-91", true
			if i%2 == 1 {
				password, want = "wrong-password", false
			}
			ok, err := CheckPassword(ctx, hash, password)
			results[i] = err == nil && ok == want
		}()
	}
	wg.Wait()
	for i, ok := range results {
		if !ok {
			t.Fatalf("caller %d got the wrong answer", i)
		}
	}
	if len(argonSlots) != 0 {
		t.Fatalf("%d hasher slots still held", len(argonSlots))
	}

	// A hash asking for 64 GiB, or for thousands of passes, is refused at once.
	parts := strings.Split(hash, "$")
	for _, params := range []string{"m=67108864,t=3,p=2", "m=65536,t=100000,p=2"} {
		parts[3] = params
		start := time.Now()
		if check(strings.Join(parts, "$"), "Saffron-Harbour-91") {
			t.Fatalf("a hash with %s was accepted", params)
		}
		if took := time.Since(start); took > 100*time.Millisecond {
			t.Fatalf("a hash with %s was computed (%v) instead of refused", params, took)
		}
	}
}

// TestPasswordHashingQueue covers the wait for a hashing slot: a caller whose
// request has ended leaves the queue at once, a caller that waited the full
// time is told the server is busy, and in neither case is a password called
// wrong or a slot left taken.
func TestPasswordHashingQueue(t *testing.T) {
	hash, err := HashPassword(context.Background(), "Saffron-Harbour-91")
	if err != nil {
		t.Fatal(err)
	}
	// Every slot taken, as during a flood of sign-ins.
	for range cap(argonSlots) {
		argonSlots <- struct{}{}
	}
	release := func() {
		for range cap(argonSlots) {
			<-argonSlots
		}
	}
	defer func(wait time.Duration) { argonMaxWait = wait }(argonMaxWait)

	// The request ended while waiting.
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if ok, err := CheckPassword(gone, hash, "Saffron-Harbour-91"); ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("an ended request: ok %v, err %v", ok, err)
	}
	if _, err := HashPassword(gone, "Saffron-Harbour-91"); !errors.Is(err, context.Canceled) {
		t.Fatalf("an ended request, hashing: %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("an ended request stayed in the queue for %v", took)
	}

	// No slot for the whole wait: busy, not "wrong password".
	argonMaxWait = 50 * time.Millisecond
	if ok, err := CheckPassword(context.Background(), hash, "Saffron-Harbour-91"); ok || !errors.Is(err, ErrBusy) {
		t.Fatalf("a full queue: ok %v, err %v", ok, err)
	}
	if _, err := HashPassword(context.Background(), "Saffron-Harbour-91"); !errors.Is(err, ErrBusy) {
		t.Fatalf("a full queue, hashing: %v", err)
	}

	// Once slots are free again the same check goes through.
	release()
	if ok, err := CheckPassword(context.Background(), hash, "Saffron-Harbour-91"); !ok || err != nil {
		t.Fatalf("after the flood: ok %v, err %v", ok, err)
	}
	if len(argonSlots) != 0 {
		t.Fatalf("%d hasher slots still held", len(argonSlots))
	}
}
