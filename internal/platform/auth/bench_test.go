package auth

import (
	"strings"
	"testing"
	"time"
)

func benchTokens(b *testing.B) (*Tokens, string) {
	b.Helper()
	now := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	tokens, err := NewTokens([]byte(strings.Repeat("k", 32)), func() time.Time { return now })
	if err != nil {
		b.Fatal(err)
	}
	raw := tokens.Issue(Principal{UserID: "01936b2f-0000-7000-8000-000000000001", SessionID: "01936b2f-0000-7000-8000-000000000002",
		Role: "tenant", Audience: AudienceApp}, 15*time.Minute)
	return tokens, raw
}

// BenchmarkVerifyFirst is the full check of a token seen for the first time
// (signature, audience, issuer, time).
func BenchmarkVerifyFirst(b *testing.B) {
	tokens, raw := benchTokens(b)
	b.ReportAllocs()
	for b.Loop() {
		tokens.mu.Lock()
		clear(tokens.verified)
		tokens.mu.Unlock()
		if _, err := tokens.Verify(raw, AudienceApp); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkVerify is the cost every signed-in request pays for its token.
func BenchmarkVerify(b *testing.B) {
	tokens, raw := benchTokens(b)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := tokens.Verify(raw, AudienceApp); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkIssue(b *testing.B) {
	tokens, _ := benchTokens(b)
	p := Principal{UserID: "01936b2f-0000-7000-8000-000000000001", SessionID: "01936b2f-0000-7000-8000-000000000002",
		Role: "tenant", Audience: AudienceApp}
	b.ReportAllocs()
	for b.Loop() {
		_ = tokens.Issue(p, 15*time.Minute)
	}
}
