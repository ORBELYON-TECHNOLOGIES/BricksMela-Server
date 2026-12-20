package jwt_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bricksmela/backend/internal/providers/jwt"
)

var b64 = base64.RawURLEncoding

// signer makes RS256 tokens with one key and serves its JWKS.
type signer struct {
	key *rsa.PrivateKey
	kid string
}

func newSigner(t *testing.T, kid string) *signer {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return &signer{key: k, kid: kid}
}

func (s *signer) jwk() map[string]string {
	return map[string]string{"kty": "RSA", "kid": s.kid, "n": b64.EncodeToString(s.key.N.Bytes()),
		"e": b64.EncodeToString(big.NewInt(int64(s.key.E)).Bytes())}
}

func (s *signer) token(t *testing.T, header map[string]any, claims map[string]any) string {
	t.Helper()
	if header == nil {
		header = map[string]any{"alg": "RS256", "kid": s.kid, "typ": "JWT"}
	}
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	unsigned := b64.EncodeToString(h) + "." + b64.EncodeToString(c)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return unsigned + "." + b64.EncodeToString(sig)
}

// jwks serves the current key set and counts fetches.
type jwks struct {
	srv     *httptest.Server
	keys    atomic.Value // []map[string]string
	status  atomic.Int32
	fetches atomic.Int32
}

func newJWKS(t *testing.T, signers ...*signer) *jwks {
	j := &jwks{}
	j.set(signers...)
	j.status.Store(http.StatusOK)
	j.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		j.fetches.Add(1)
		if s := int(j.status.Load()); s != http.StatusOK {
			w.WriteHeader(s)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": j.keys.Load()})
	}))
	t.Cleanup(j.srv.Close)
	return j
}

func (j *jwks) set(signers ...*signer) {
	keys := []map[string]string{{"kty": "EC", "kid": "ec-key", "crv": "P-256"}} // ignored: RSA only
	for _, s := range signers {
		keys = append(keys, s.jwk())
	}
	j.keys.Store(keys)
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func claims(now time.Time) map[string]any {
	return map[string]any{"iss": "https://accounts.google.com", "sub": "123", "aud": "client-1",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "email": "a@example.com"}
}

func TestVerify(t *testing.T) {
	ctx := context.Background()
	s := newSigner(t, "k1")
	ks := newJWKS(t, s)
	clk := &clock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
	v := jwt.NewVerifier(ks.srv.URL, ks.srv.Client(), clk.now)

	c, err := v.Verify(ctx, s.token(t, nil, claims(clk.t)))
	if err != nil {
		t.Fatalf("valid token: %v", err)
	}
	if c.Issuer != "https://accounts.google.com" || c.Subject != "123" || c.Raw["email"] != "a@example.com" ||
		!c.HasAudience("other", "client-1") || c.HasAudience("other") || !c.Expiry.Equal(clk.t.Add(time.Hour)) {
		t.Fatalf("claims: %+v", c)
	}
	multi := claims(clk.t)
	multi["aud"] = []any{"a", 7, "b"}
	if c, err := v.Verify(ctx, s.token(t, nil, multi)); err != nil || !c.HasAudience("b") || len(c.Audience) != 2 {
		t.Fatalf("audience list: %+v %v", c, err)
	}

	// Refusals: every one must fail, never panic.
	expired := claims(clk.t.Add(-2 * time.Hour))
	future := claims(clk.t.Add(5 * time.Minute))
	noExp := claims(clk.t)
	delete(noExp, "exp")
	good := s.token(t, nil, claims(clk.t))
	parts := strings.Split(good, ".")
	other := newSigner(t, "k1") // same key ID, different key: a forgery
	tampered := claims(clk.t)
	tampered["sub"] = "admin"
	for name, tok := range map[string]string{
		"empty":             "",
		"two parts":         "a.b",
		"oversized":         strings.Repeat("a", 8193) + ".b.c",
		"bad header":        "!!!." + parts[1] + "." + parts[2],
		"alg none":          s.token(t, map[string]any{"alg": "none", "kid": "k1"}, claims(clk.t)),
		"alg HS256":         s.token(t, map[string]any{"alg": "HS256", "kid": "k1"}, claims(clk.t)),
		"no key ID":         s.token(t, map[string]any{"alg": "RS256"}, claims(clk.t)),
		"bad signature b64": parts[0] + "." + parts[1] + ".!!!",
		"tampered payload":  parts[0] + "." + strings.Split(s.token(t, nil, tampered), ".")[1] + "." + parts[2],
		"forged key":        other.token(t, nil, claims(clk.t)),
		"expired":           s.token(t, nil, expired),
		"issued in future":  s.token(t, nil, future),
		"no expiry":         s.token(t, nil, noExp),
	} {
		if _, err := v.Verify(ctx, tok); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Within the 60-second skew an expiry is still accepted.
	edge := claims(clk.t.Add(-time.Hour - 30*time.Second))
	if _, err := v.Verify(ctx, s.token(t, nil, edge)); err != nil {
		t.Fatalf("within clock skew: %v", err)
	}
	// A bad payload that is still signed.
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "k1"})
	unsigned := b64.EncodeToString(h) + "." + b64.EncodeToString([]byte("not json"))
	sum := sha256.Sum256([]byte(unsigned))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, s.key, crypto.SHA256, sum[:])
	if _, err := v.Verify(ctx, unsigned+"."+b64.EncodeToString(sig)); err == nil {
		t.Fatal("signed non-JSON payload accepted")
	}
}

func TestKeyRotationAndOutages(t *testing.T) {
	ctx := context.Background()
	s1, s2 := newSigner(t, "k1"), newSigner(t, "k2")
	ks := newJWKS(t, s1)
	clk := &clock{t: time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)}
	v := jwt.NewVerifier(ks.srv.URL, ks.srv.Client(), clk.now)

	if _, err := v.Verify(ctx, s1.token(t, nil, claims(clk.t))); err != nil {
		t.Fatal(err)
	}
	// Unknown key IDs refetch at most once a minute.
	for range 5 {
		if _, err := v.Verify(ctx, s2.token(t, nil, claims(clk.t))); err == nil {
			t.Fatal("unknown key accepted")
		}
	}
	if n := ks.fetches.Load(); n != 1 {
		t.Fatalf("forged key IDs fetched the key set %d times", n)
	}
	// The provider rotates in k2: picked up after a minute.
	ks.set(s1, s2)
	clk.t = clk.t.Add(2 * time.Minute)
	if _, err := v.Verify(ctx, s2.token(t, nil, claims(clk.t))); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
	// Cached keys serve without a fetch.
	before := ks.fetches.Load()
	if _, err := v.Verify(ctx, s1.token(t, nil, claims(clk.t))); err != nil || ks.fetches.Load() != before {
		t.Fatalf("cached key: %v, fetches %d -> %d", err, before, ks.fetches.Load())
	}
	// After 6 hours keys are refreshed; when the provider is down the cached
	// key still works.
	ks.status.Store(http.StatusInternalServerError)
	clk.t = clk.t.Add(7 * time.Hour)
	if _, err := v.Verify(ctx, s1.token(t, nil, claims(clk.t))); err != nil {
		t.Fatalf("cached key during an outage: %v", err)
	}
	// A fresh verifier with the provider down has nothing to trust.
	cold := jwt.NewVerifier(ks.srv.URL, ks.srv.Client(), clk.now)
	if _, err := cold.Verify(ctx, s1.token(t, nil, claims(clk.t))); err == nil {
		t.Fatal("no keys, but accepted")
	}
	// A key set without RSA keys, or not JSON, is refused.
	ks.status.Store(http.StatusOK)
	ks.set()
	if _, err := jwt.NewVerifier(ks.srv.URL, ks.srv.Client(), clk.now).Verify(ctx, s1.token(t, nil, claims(clk.t))); err == nil {
		t.Fatal("empty key set accepted")
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }))
	defer bad.Close()
	if _, err := jwt.NewVerifier(bad.URL, bad.Client(), clk.now).Verify(ctx, s1.token(t, nil, claims(clk.t))); err == nil {
		t.Fatal("non-JSON key set accepted")
	}
	if _, err := jwt.NewVerifier("http://127.0.0.1:1/keys", nil, nil).Verify(ctx, s1.token(t, nil, claims(time.Now()))); err == nil {
		t.Fatal("unreachable key set accepted")
	}
}
