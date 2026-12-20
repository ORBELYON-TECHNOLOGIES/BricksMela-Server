package secure

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPasswordHashing covers AUTH-02: a hash checks its own password only,
// many sign-ins at once all get the right answer through the bounded hasher,
// and a stored hash that asks for absurd memory or time is refused, not run.
func TestPasswordHashing(t *testing.T) {
	hash, err := HashPassword("Saffron-Harbour-91")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("hash parameters: %s", hash)
	}
	if !CheckPassword(hash, "Saffron-Harbour-91") || CheckPassword(hash, "Saffron-Harbour-92") || CheckPassword("", "Saffron-Harbour-91") {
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
			if i%2 == 0 {
				results[i] = CheckPassword(hash, "Saffron-Harbour-91")
			} else {
				results[i] = !CheckPassword(hash, "wrong-password")
			}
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
		if CheckPassword(strings.Join(parts, "$"), "Saffron-Harbour-91") {
			t.Fatalf("a hash with %s was accepted", params)
		}
		if took := time.Since(start); took > 100*time.Millisecond {
			t.Fatalf("a hash with %s was computed (%v) instead of refused", params, took)
		}
	}
}
