package google

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"testing"
	"time"
)

var b64 = base64.RawURLEncoding

// keyServer answers every request with the JWKS of one key, standing in
// for Google's certificate endpoints.
type keyServer struct{ key *rsa.PrivateKey }

func (k keyServer) RoundTrip(*http.Request) (*http.Response, error) {
	body, _ := json.Marshal(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "g1",
		"n": b64.EncodeToString(k.key.N.Bytes()), "e": b64.EncodeToString(big.NewInt(int64(k.key.E)).Bytes())}}})
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
}

func sign(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "g1"})
	c, _ := json.Marshal(claims)
	unsigned := b64.EncodeToString(h) + "." + b64.EncodeToString(c)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return unsigned + "." + b64.EncodeToString(sig)
}

func TestIDTokens(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: keyServer{key}}
	ctx := context.Background()
	now := time.Now()
	claims := func(change func(map[string]any)) string {
		c := map[string]any{"iss": "https://accounts.google.com", "aud": "web-client", "sub": "g-42", "email": "Tina@Example.com",
			"email_verified": true, "name": "Tina Paul", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
		if change != nil {
			change(c)
		}
		return sign(t, key, c)
	}

	if _, err := NewIDTokens(nil, client).Verify(ctx, claims(nil)); err == nil {
		t.Fatal("sign-in without audiences configured")
	}
	g := NewIDTokens([]string{"android-client", "web-client"}, client)
	id, err := g.Verify(ctx, claims(nil))
	if err != nil || id.Subject != "g-42" || id.Email != "tina@example.com" || id.Name != "Tina Paul" {
		t.Fatalf("identity: %+v %v", id, err)
	}
	if _, err := g.Verify(ctx, claims(func(c map[string]any) { c["iss"] = "accounts.google.com" })); err != nil {
		t.Fatalf("issuer without scheme: %v", err)
	}
	for name, change := range map[string]func(map[string]any){
		"wrong issuer":       func(c map[string]any) { c["iss"] = "https://evil.example.com" },
		"wrong audience":     func(c map[string]any) { c["aud"] = "someone-else" },
		"unverified email":   func(c map[string]any) { c["email_verified"] = false },
		"no email":           func(c map[string]any) { delete(c, "email") },
		"no subject":         func(c map[string]any) { delete(c, "sub") },
		"verified as string": func(c map[string]any) { c["email_verified"] = "true" },
		"expired":            func(c map[string]any) { c["exp"] = now.Add(-time.Hour).Unix() },
	} {
		if _, err := g.Verify(ctx, claims(change)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := g.Verify(ctx, "not-a-token"); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestAppCheck(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	a := NewAppCheck("123456", &http.Client{Transport: keyServer{key}})
	ctx := context.Background()
	now := time.Now()
	token := func(iss string, aud any) string {
		return sign(t, key, map[string]any{"iss": iss, "aud": aud, "sub": "1:123456:android:abc",
			"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	}
	if err := a.Verify(ctx, token("https://firebaseappcheck.googleapis.com/123456", []any{"projects/123456", "projects/bricksmela"})); err != nil {
		t.Fatalf("genuine app: %v", err)
	}
	for name, tok := range map[string]string{
		"missing":       "",
		"other project": token("https://firebaseappcheck.googleapis.com/999", []any{"projects/999"}),
		"wrong aud":     token("https://firebaseappcheck.googleapis.com/123456", "projects/999"),
		"garbage":       "x.y.z",
	} {
		if err := a.Verify(ctx, tok); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTokenSource(t *testing.T) {
	ctx := context.Background()
	if _, err := TokenSource(ctx, nil); err == nil {
		t.Fatal("no credentials accepted")
	}
	if _, err := TokenSource(ctx, []byte(`{"type":"authorized_user"}`)); err == nil {
		t.Fatal("a user credential is not a service account")
	}
	if _, err := TokenSource(ctx, []byte("{not json")); err == nil {
		t.Fatal("broken credentials accepted")
	}
}
