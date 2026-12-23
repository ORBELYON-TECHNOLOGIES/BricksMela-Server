// Package jwt verifies RS256 JSON Web Tokens against a provider's published
// key set: Google ID tokens (AUTH-03) and Firebase App Check tokens
// (AUTH-10). Keys are cached and refreshed when an unknown key ID appears.
package jwt

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Claims are the registered claims every verified token carries, plus the
// raw payload for provider-specific fields.
type Claims struct {
	Issuer   string
	Subject  string
	Audience []string
	Expiry   time.Time
	IssuedAt time.Time
	Raw      map[string]any
}

// Verifier checks tokens signed by keys from one JWKS URL.
type Verifier struct {
	url    string
	client *http.Client
	now    func() time.Time

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

// NewVerifier verifies tokens against the keys published at jwksURL. A nil
// client or a nil clock means the default.
func NewVerifier(jwksURL string, client *http.Client, now func() time.Time) *Verifier {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	if now == nil {
		now = time.Now
	}
	return &Verifier{url: jwksURL, client: client, now: now}
}

var b64 = base64.RawURLEncoding

// Verify checks the signature and time claims and returns the claims; the
// caller checks issuer and audience for its provider.
func (v *Verifier) Verify(ctx context.Context, token string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > 8192 {
		return nil, errors.New("jwt: malformed")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		Typ string `json:"typ"`
	}
	if err := decodePart(parts[0], &header); err != nil || header.Alg != "RS256" || header.Kid == "" {
		return nil, errors.New("jwt: unsupported header")
	}
	key, err := v.key(ctx, header.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("jwt: bad signature encoding")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig); err != nil {
		return nil, errors.New("jwt: bad signature")
	}
	var raw map[string]any
	if err := decodePart(parts[1], &raw); err != nil {
		return nil, errors.New("jwt: bad payload")
	}
	c := &Claims{Raw: raw}
	c.Issuer, _ = raw["iss"].(string)
	c.Subject, _ = raw["sub"].(string)
	switch aud := raw["aud"].(type) {
	case string:
		c.Audience = []string{aud}
	case []any:
		for _, a := range aud {
			if s, ok := a.(string); ok {
				c.Audience = append(c.Audience, s)
			}
		}
	}
	exp, hasExpiry := raw["exp"].(float64)
	iat, _ := raw["iat"].(float64)
	if !hasExpiry {
		return nil, errors.New("jwt: no expiry")
	}
	c.Expiry = time.Unix(int64(exp), 0)
	c.IssuedAt = time.Unix(int64(iat), 0)
	now := v.now()
	const skew = 60 * time.Second
	if now.After(c.Expiry.Add(skew)) {
		return nil, errors.New("jwt: expired")
	}
	if iat > 0 && c.IssuedAt.After(now.Add(skew)) {
		return nil, errors.New("jwt: issued in the future")
	}
	return c, nil
}

// HasAudience reports whether any of want is in the token's audience.
func (c *Claims) HasAudience(want ...string) bool {
	for _, a := range c.Audience {
		if slices.Contains(want, a) {
			return true
		}
	}
	return false
}

func decodePart(part string, v any) error {
	b, err := b64.DecodeString(part)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (v *Verifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if k, ok := v.keys[kid]; ok && v.now().Sub(v.fetched) < 6*time.Hour {
		return k, nil
	}
	// Refresh at most once a minute, so forged key IDs cannot hammer the provider.
	if v.now().Sub(v.fetched) > time.Minute || v.keys == nil {
		if err := v.fetch(ctx); err != nil {
			if k, ok := v.keys[kid]; ok {
				return k, nil
			}
			return nil, err
		}
	}
	k, ok := v.keys[kid]
	if !ok {
		return nil, errors.New("jwt: unknown key")
	}
	return k, nil
}

func (v *Verifier) fetch(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.url, nil)
	if err != nil {
		return err
	}
	res, err := v.client.Do(req)
	if err != nil {
		return fmt.Errorf("jwt: fetch keys: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("jwt: fetch keys: status %d", res.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, res.Body, 1<<20)).Decode(&set); err != nil {
		return fmt.Errorf("jwt: decode keys: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(set.Keys))
	for _, k := range set.Keys {
		if k.Kty != "RSA" {
			continue
		}
		n, modulusErr := b64.DecodeString(k.N)
		e, exponentErr := b64.DecodeString(k.E)
		if modulusErr != nil || exponentErr != nil || len(e) > 4 {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	if len(keys) == 0 {
		return errors.New("jwt: no usable keys")
	}
	v.keys, v.fetched = keys, v.now()
	return nil
}
