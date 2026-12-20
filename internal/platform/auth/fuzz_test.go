package auth

import (
	"strings"
	"testing"
	"time"
)

// FuzzVerifyToken (AUTH-05, SEC-06): any bearer token is either a genuine,
// unexpired token for its audience or refused; a token is never accepted
// for the other audience, and a changed token never verifies.
func FuzzVerifyToken(f *testing.F) {
	now := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)
	tokens, err := NewTokens([]byte(strings.Repeat("k", 32)), func() time.Time { return now })
	if err != nil {
		f.Fatal(err)
	}
	app := tokens.Issue(Principal{UserID: "u1", SessionID: "s1", Role: "tenant", Audience: AudienceApp}, 15*time.Minute)
	f.Add(app)
	f.Add("v4.public.x")
	f.Add("")
	f.Fuzz(func(t *testing.T, raw string) {
		p, err := tokens.Verify(raw, AudienceApp)
		if err != nil {
			return
		}
		if raw != app {
			t.Fatalf("a token that was never issued verified: %q -> %+v", raw, p)
		}
		if _, err := tokens.Verify(raw, AudienceStaff); err == nil {
			t.Fatal("an app token was accepted for staff")
		}
	})
}
