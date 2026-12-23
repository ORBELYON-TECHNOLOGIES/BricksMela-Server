// Package auth issues and checks access tokens (PASETO v4.public, Ed25519,
// AUTH-05) and carries the signed-in principal through a request. App users
// and staff use different audiences, so a user token never opens a staff
// endpoint (section 25.1).
package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"aidanwoods.dev/go-paseto"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/kv"
)

const (
	AudienceApp   = "bricksmela-app"
	AudienceStaff = "bricksmela-staff"
	issuer        = "bricksmela"
)

// Principal is who is calling.
type Principal struct {
	UserID    string
	SessionID string
	Role      string // owner, broker, tenant; or "staff"
	Audience  string
}

// Tokens signs and verifies access tokens.
type Tokens struct {
	secret paseto.V4AsymmetricSecretKey
	public paseto.V4AsymmetricPublicKey
	now    func() time.Time

	// verified remembers tokens whose signature and claims were already
	// checked, by the SHA-256 of the token, until they expire. An app sends
	// the same access token with every request for 15 minutes; checking its
	// Ed25519 signature each time costs about a quarter of a millisecond of
	// CPU. Only tokens that passed the full check are remembered, so a forged
	// token can neither be accepted from here nor fill it. Revocation and
	// account status are checked after Verify, on every request, as before.
	mu       sync.RWMutex
	verified map[[sha256.Size]byte]verifiedToken
}

type verifiedToken struct {
	p         Principal
	notBefore time.Time
	expires   time.Time
}

// verifiedMax bounds the memory of the verified-token cache (about 150 bytes
// an entry). When it is full the expired entries go; if every entry is still
// valid the cache starts again, and those tokens are checked in full once.
const verifiedMax = 1 << 16

// NewTokens builds the signer from a 32-byte Ed25519 seed.
func NewTokens(seed []byte, now func() time.Time) (*Tokens, error) {
	sk, err := paseto.NewV4AsymmetricSecretKeyFromSeed(hex.EncodeToString(seed))
	if err != nil {
		return nil, errors.New("auth: invalid token seed")
	}
	if now == nil {
		now = time.Now
	}
	return &Tokens{secret: sk, public: sk.Public(), now: now, verified: map[[sha256.Size]byte]verifiedToken{}}, nil
}

// Issue signs an access token valid for ttl.
func (t *Tokens) Issue(p Principal, ttl time.Duration) string {
	now := t.now()
	tok := paseto.NewToken()
	tok.SetIssuer(issuer)
	tok.SetAudience(p.Audience)
	tok.SetSubject(p.UserID)
	tok.SetIssuedAt(now)
	tok.SetNotBefore(now)
	tok.SetExpiration(now.Add(ttl))
	tok.SetString("sid", p.SessionID)
	tok.SetString("role", p.Role)
	return tok.V4Sign(t.secret, nil)
}

// Verify checks signature, audience, issuer and time, and returns the principal.
func (t *Tokens) Verify(raw, audience string) (Principal, error) {
	now := t.now()
	key := sha256.Sum256([]byte(raw))
	t.mu.RLock()
	seen, ok := t.verified[key]
	t.mu.RUnlock()
	// The same token, for the same audience, inside the time it was valid
	// for: the full check would give the same answer.
	if ok && seen.p.Audience == audience && !now.Before(seen.notBefore) && now.Before(seen.expires) {
		return seen.p, nil
	}
	parser := paseto.NewParserWithoutExpiryCheck()
	parser.AddRule(paseto.ForAudience(audience), paseto.IssuedBy(issuer), paseto.ValidAt(now))
	tok, err := parser.ParseV4Public(t.public, raw, nil)
	if err != nil {
		return Principal{}, errors.New("auth: invalid token")
	}
	sub, subErr := tok.GetSubject()
	sid, sidErr := tok.GetString("sid")
	role, roleErr := tok.GetString("role")
	if subErr != nil || sidErr != nil || roleErr != nil || sub == "" || sid == "" {
		return Principal{}, errors.New("auth: incomplete token")
	}
	p := Principal{UserID: sub, SessionID: sid, Role: role, Audience: audience}
	expires, expiresErr := tok.GetExpiration()
	notBefore, notBeforeErr := tok.GetNotBefore()
	issued, issuedErr := tok.GetIssuedAt()
	if expiresErr == nil && notBeforeErr == nil && issuedErr == nil {
		if issued.After(notBefore) {
			notBefore = issued
		}
		t.remember(key, verifiedToken{p: p, notBefore: notBefore, expires: expires}, now)
	}
	return p, nil
}

func (t *Tokens) remember(key [sha256.Size]byte, v verifiedToken, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.verified) >= verifiedMax {
		for k, old := range t.verified {
			if !now.Before(old.expires) {
				delete(t.verified, k)
			}
		}
		if len(t.verified) >= verifiedMax {
			clear(t.verified)
		}
	}
	t.verified[key] = v
}

type ctxKey struct{}

// From returns the principal of a signed-in request.
func From(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// With stores a principal in ctx.
func With(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// StatusChecker refuses principals whose account may not act (suspended,
// banned or deleted users, disabled staff). It is consulted on every request.
type StatusChecker func(ctx context.Context, p Principal) error

// RevokedChecker reads from the database whether a session was revoked; it
// stands in for the Redis deny-list during a Redis outage.
type RevokedChecker func(ctx context.Context, sessionID string) (bool, error)

// Middleware reads an optional bearer token. Requests without a token pass
// as guests; requests with a bad, expired or revoked token get 401 so the
// app refreshes or signs out (it never silently becomes a guest).
func Middleware(tokens *Tokens, audience string, store *kv.Store, check StatusChecker, revoked RevokedChecker) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := r.Header.Get("Authorization")
			// A refresh never depends on the access token it replaces, which
			// is usually expired by then; webhooks carry the provider's own
			// credentials, checked by their handlers.
			if h == "" || strings.HasSuffix(r.URL.Path, "/auth/refresh") || strings.Contains(r.URL.Path, "/webhooks/") {
				next.ServeHTTP(w, r)
				return
			}
			raw, ok := strings.CutPrefix(h, "Bearer ")
			if !ok {
				httpx.WriteError(w, r, apperr.New(apperr.Unauthorized))
				return
			}
			p, err := tokens.Verify(strings.TrimSpace(raw), audience)
			if err != nil {
				httpx.WriteError(w, r, apperr.New(apperr.Unauthorized))
				return
			}
			denied, err := store.Denied(r.Context(), p.SessionID)
			if kv.IsDown(err) && revoked != nil {
				denied, err = revoked(r.Context(), p.SessionID)
			}
			if err != nil {
				httpx.WriteError(w, r, err)
				return
			}
			if denied {
				httpx.WriteError(w, r, apperr.New(apperr.Unauthorized))
				return
			}
			if check != nil {
				if err := check(r.Context(), p); err != nil {
					httpx.WriteError(w, r, err)
					return
				}
			}
			next.ServeHTTP(w, r.WithContext(With(r.Context(), p)))
		})
	}
}

// Require returns the principal or UNAUTHORIZED.
func Require(ctx context.Context) (Principal, error) {
	p, ok := From(ctx)
	if !ok {
		return Principal{}, apperr.New(apperr.Unauthorized)
	}
	return p, nil
}

// RequireRole returns the principal if it has one of roles, else FORBIDDEN.
func RequireRole(ctx context.Context, roles ...string) (Principal, error) {
	p, err := Require(ctx)
	if err != nil {
		return p, err
	}
	for _, r := range roles {
		if p.Role == r {
			return p, nil
		}
	}
	return p, apperr.New(apperr.Forbidden)
}
