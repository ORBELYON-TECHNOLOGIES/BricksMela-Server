package auth

import (
	"crypto/sha256"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestVerifiedTokenCache (AUTH-05): remembering a verified token never
// changes the answer. A token is refused once it expires, is never accepted
// for the other audience, a changed token is refused, and the memory is
// bounded.
func TestVerifiedTokenCache(t *testing.T) {
	now := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
	tokens, err := NewTokens([]byte(strings.Repeat("k", 32)), clock)
	if err != nil {
		t.Fatal(err)
	}
	want := Principal{UserID: "u1", SessionID: "s1", Role: "tenant", Audience: AudienceApp}
	raw := tokens.Issue(want, 15*time.Minute)

	for i := range 3 {
		got, err := tokens.Verify(raw, AudienceApp)
		if err != nil || got != want {
			t.Fatalf("check %d: %+v %v", i+1, got, err)
		}
	}
	if len(tokens.verified) != 1 {
		t.Fatalf("%d tokens remembered, want 1", len(tokens.verified))
	}
	// Remembered for the app; still refused for staff.
	if _, err := tokens.Verify(raw, AudienceStaff); err == nil {
		t.Fatal("a remembered app token was accepted for staff")
	}
	// A changed token is refused and not remembered.
	forged := raw[:len(raw)-2] + "AA"
	if forged == raw {
		forged = raw[:len(raw)-2] + "BB"
	}
	if _, err := tokens.Verify(forged, AudienceApp); err == nil {
		t.Fatal("a changed token verified")
	}
	if _, err := tokens.Verify("v4.public.", AudienceApp); err == nil {
		t.Fatal("an empty token verified")
	}
	if len(tokens.verified) != 1 {
		t.Fatalf("a refused token was remembered: %d entries", len(tokens.verified))
	}
	// Used from many requests at once.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				if got, err := tokens.Verify(raw, AudienceApp); err != nil || got != want {
					t.Errorf("concurrent check: %+v %v", got, err)
					return
				}
			}
		}()
	}
	wg.Wait()

	// One second before the end it is valid; one second after it is not,
	// although it is still remembered.
	advance(15*time.Minute - time.Second)
	if _, err := tokens.Verify(raw, AudienceApp); err != nil {
		t.Fatalf("one second before expiry: %v", err)
	}
	advance(2 * time.Second)
	if _, err := tokens.Verify(raw, AudienceApp); err == nil {
		t.Fatal("an expired token was accepted from memory")
	}
	// A clock set back before the token was issued refuses it too.
	advance(-16 * time.Minute)
	if _, err := tokens.Verify(raw, AudienceApp); err == nil {
		t.Fatal("a token was accepted before it was issued")
	}
	advance(16 * time.Minute)

	// Bounded: a full memory drops the expired entries first.
	fresh := tokens.Issue(want, 15*time.Minute)
	tokens.mu.Lock()
	for i := range verifiedMax {
		var k [sha256.Size]byte
		k[0], k[1], k[2], k[3] = byte(i), byte(i>>8), byte(i>>16), 1
		tokens.verified[k] = verifiedToken{p: want, expires: now.Add(-time.Minute)}
	}
	tokens.mu.Unlock()
	if _, err := tokens.Verify(fresh, AudienceApp); err != nil {
		t.Fatal(err)
	}
	if n := len(tokens.verified); n != 1 {
		t.Fatalf("after the expired entries were dropped: %d entries, want 1", n)
	}
	// Full of tokens that are all still valid: it starts again, and stays
	// within its bound.
	tokens.mu.Lock()
	for i := range verifiedMax {
		var k [sha256.Size]byte
		k[0], k[1], k[2], k[3] = byte(i), byte(i>>8), byte(i>>16), 2
		tokens.verified[k] = verifiedToken{p: want, expires: now.Add(time.Minute)}
	}
	tokens.mu.Unlock()
	other := tokens.Issue(Principal{UserID: "u2", SessionID: "s2", Role: "owner", Audience: AudienceApp}, 15*time.Minute)
	if _, err := tokens.Verify(other, AudienceApp); err != nil {
		t.Fatal(err)
	}
	if n := len(tokens.verified); n > verifiedMax || n != 1 {
		t.Fatalf("a full memory kept %d entries", n)
	}
	if got, err := tokens.Verify(fresh, AudienceApp); err != nil || got != want {
		t.Fatalf("a token dropped from memory is checked in full again: %+v %v", got, err)
	}
}
