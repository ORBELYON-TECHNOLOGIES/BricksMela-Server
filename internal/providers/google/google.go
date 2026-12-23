// Package google verifies Google sign-in ID tokens (AUTH-03) and Firebase
// App Check tokens (AUTH-10), and supplies service-account access tokens for
// Firebase Cloud Messaging and the Google Play Developer API.
package google

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
	googleoauth "golang.org/x/oauth2/google"

	"bricksmela/backend/internal/providers/jwt"
)

// Identity is a verified Google account.
type Identity struct {
	Subject string
	Email   string
	Name    string
}

// IDTokens verifies Google ID tokens on the server: signature, issuer,
// audience and expiry (AUTH-03).
type IDTokens struct {
	v         *jwt.Verifier
	audiences []string
}

// NewIDTokens verifies Google sign-in ID tokens issued to one of audiences.
func NewIDTokens(audiences []string, client *http.Client) *IDTokens {
	return &IDTokens{v: jwt.NewVerifier("https://www.googleapis.com/oauth2/v3/certs", client, nil), audiences: audiences}
}

// Verify returns the verified identity. Only verified emails are accepted.
func (g *IDTokens) Verify(ctx context.Context, idToken string) (Identity, error) {
	if len(g.audiences) == 0 {
		return Identity{}, errors.New("google: sign-in not configured")
	}
	c, err := g.v.Verify(ctx, idToken)
	if err != nil {
		return Identity{}, err
	}
	if c.Issuer != "accounts.google.com" && c.Issuer != "https://accounts.google.com" {
		return Identity{}, errors.New("google: wrong issuer")
	}
	if !c.HasAudience(g.audiences...) {
		return Identity{}, errors.New("google: wrong audience")
	}
	email, _ := c.Raw["email"].(string)
	verified, _ := c.Raw["email_verified"].(bool)
	if c.Subject == "" || email == "" || !verified {
		return Identity{}, errors.New("google: email not verified")
	}
	name, _ := c.Raw["name"].(string)
	return Identity{Subject: c.Subject, Email: strings.ToLower(email), Name: name}, nil
}

// AppCheck verifies Firebase App Check tokens (Play Integrity) sent in the
// X-Firebase-AppCheck header on sensitive endpoints.
type AppCheck struct {
	v       *jwt.Verifier
	project string
}

// NewAppCheck verifies Firebase App Check tokens of the project.
func NewAppCheck(projectNumber string, client *http.Client) *AppCheck {
	return &AppCheck{v: jwt.NewVerifier("https://firebaseappcheck.googleapis.com/v1/jwks", client, nil), project: projectNumber}
}

// Verify reports whether the token proves a genuine app on a genuine device.
func (a *AppCheck) Verify(ctx context.Context, token string) error {
	if token == "" {
		return errors.New("appcheck: missing token")
	}
	c, err := a.v.Verify(ctx, token)
	if err != nil {
		return err
	}
	if c.Issuer != "https://firebaseappcheck.googleapis.com/"+a.project {
		return errors.New("appcheck: wrong issuer")
	}
	if !c.HasAudience("projects/" + a.project) {
		return errors.New("appcheck: wrong audience")
	}
	return nil
}

// TokenSource returns OAuth access tokens for the service account in
// credentialsJSON with the given scopes, cached until shortly before expiry.
func TokenSource(ctx context.Context, credentialsJSON []byte, scopes ...string) (oauth2.TokenSource, error) {
	if len(credentialsJSON) == 0 {
		return nil, errors.New("google: no service account configured")
	}
	// Tokens are fetched with a bounded client: the fetch happens under the
	// token source's lock, and one that never returned would hold up every
	// push message and Google Play check behind it.
	ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: 15 * time.Second})
	creds, err := googleoauth.CredentialsFromJSONWithType(ctx, credentialsJSON, googleoauth.ServiceAccount, scopes...)
	if err != nil {
		return nil, errors.New("google: invalid service account")
	}
	return oauth2.ReuseTokenSourceWithExpiry(nil, creds.TokenSource, 2*time.Minute), nil
}
