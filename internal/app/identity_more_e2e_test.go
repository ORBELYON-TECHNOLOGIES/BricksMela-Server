package app_test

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

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/providers/google"

	"github.com/jackc/pgx/v5"
)

// googleKeys answers Google's certificate URL with one test key, so real
// RS256 ID tokens can be verified end to end without the network.
type googleKeys struct{ key *rsa.PrivateKey }

func (g googleKeys) RoundTrip(*http.Request) (*http.Response, error) {
	enc := base64.RawURLEncoding
	body, _ := json.Marshal(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "test",
		"n": enc.EncodeToString(g.key.N.Bytes()), "e": enc.EncodeToString(big.NewInt(int64(g.key.E)).Bytes())}}})
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
}

func (g googleKeys) idToken(t *testing.T, now time.Time, sub, email string, verified bool) string {
	t.Helper()
	enc := base64.RawURLEncoding
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "test"})
	c, _ := json.Marshal(map[string]any{"iss": "https://accounts.google.com", "aud": "web-client", "sub": sub, "email": email,
		"email_verified": verified, "name": "Gita Sharma", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	unsigned := enc.EncodeToString(h) + "." + enc.EncodeToString(c)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return unsigned + "." + enc.EncodeToString(sig)
}

// TestGoogleSignIn covers AUTH-03: verified tokens only, linking to the
// account with the same email, a role needed for new users, and (a fixed
// bug) signing in to the linked account after its email has changed.
func TestGoogleSignIn(t *testing.T) {
	e := apptest.New(t)
	web := e.Client("/v1")
	google := func(token string, form map[string]any) *apptest.Response {
		return web.Do(http.MethodPost, "/auth/google", map[string]any{"idToken": token, "signUp": form}, "")
	}
	if r := google("x.y.z", nil); r.Status != http.StatusServiceUnavailable {
		t.Fatalf("Google sign-in without set-up: %s", r.Raw)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g := googleKeys{key}
	e.App.D.Google = google_(g)
	now := func() time.Time { return time.Now() } // token times are checked against the wall clock

	if r := google("not-a-token", nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("garbage token: %s", r.Raw)
	}
	if r := google(g.idToken(t, now(), "g-1", "tina@example.com", false), nil); r.Status != http.StatusUnauthorized {
		t.Fatalf("unverified Google email: %s", r.Raw)
	}

	// An existing account with the same email is linked and signed in.
	signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	linked := google(g.idToken(t, now(), "g-1", "Tina@Example.com", true), nil).Must(t, http.StatusOK)
	if u := linked.Body["user"].(map[string]any); u["email"] != "tina@example.com" || u["role"] != "tenant" {
		t.Fatalf("linked sign-in: %s", linked.Raw)
	}

	// A new Google user must choose a role; the form is checked.
	gita := g.idToken(t, now(), "g-2", "gita@example.com", true)
	if r := google(gita, nil); r.Code() != "NOT_FOUND" {
		t.Fatalf("new Google user without a role: %s", r.Raw)
	}
	if r := google(gita, map[string]any{"role": "admin", "ageConfirmed": true, "termsAccepted": true}); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("bad role: %s", r.Raw)
	}
	if r := google(gita, map[string]any{"role": "owner", "ageConfirmed": false, "termsAccepted": true}); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("under 18: %s", r.Raw)
	}
	made := google(gita, map[string]any{"role": "owner", "ageConfirmed": true, "termsAccepted": true}).Must(t, http.StatusOK)
	if u := made.Body["user"].(map[string]any); u["fullName"] != "Gita Sharma" || u["role"] != "owner" || u["hasPassword"] != false {
		t.Fatalf("new Google account: %s", made.Raw)
	}
	again := google(gita, nil).Must(t, http.StatusOK)
	if again.Body["user"].(map[string]any)["id"] != made.Body["user"].(map[string]any)["id"] {
		t.Fatal("a second Google sign-in made another account")
	}

	// Tina changes her BricksMela email; Google still signs her in to her
	// own account (it used to look the account up again by the old email).
	tina := signIn(t, e, "tina@example.com")
	e.Advance(2 * time.Minute)
	tina.Do(http.MethodPost, "/me/email/change", map[string]any{"email": "tina.new@example.com"}, "").Must(t, http.StatusNoContent)
	tina.Do(http.MethodPost, "/me/email/change/confirm", map[string]any{"email": "tina.new@example.com",
		"oldCode": e.Mail.Code("tina@example.com"), "newCode": e.Mail.Code("tina.new@example.com")}, "").Must(t, http.StatusOK)
	after := google(g.idToken(t, now(), "g-1", "tina@example.com", true), nil).Must(t, http.StatusOK)
	if u := after.Body["user"].(map[string]any); u["id"] != linked.Body["user"].(map[string]any)["id"] || u["email"] != "tina.new@example.com" {
		t.Fatalf("Google sign-in after an email change: %s", after.Raw)
	}
	// Someone else now registers the address Tina gave up. Google still
	// signs Tina in to the account her Google ID is linked to (the lookup
	// used to prefer the account found by email, and then failed for good).
	signUp(t, e, "tenant", "tina@example.com", "Other Person")
	still := google(g.idToken(t, now(), "g-1", "tina@example.com", true), nil).Must(t, http.StatusOK)
	if u := still.Body["user"].(map[string]any); u["id"] != linked.Body["user"].(map[string]any)["id"] {
		t.Fatalf("Google sign-in when another account has the old address: %s", still.Raw)
	}

	e.Set(settings.FeatureGoogleSignIn, false)
	if r := google(gita, nil); r.Code() != "FEATURE_OFF" {
		t.Fatalf("Google sign-in switched off: %s", r.Raw)
	}
}

func google_(g googleKeys) *google.IDTokens {
	return google.NewIDTokens([]string{"web-client"}, &http.Client{Transport: g})
}

// TestPasswordResetAndPrefs covers AUTH-02 reset (code, password rules,
// every session signed out) and NOTIF-02 preferences.
func TestPasswordResetAndPrefs(t *testing.T) {
	e := apptest.New(t)
	u := signUp(t, e, "tenant", "ravi@example.com", "Ravi Sen")
	web := e.Client("/v1")
	reset := func(email, code, pw string) *apptest.Response {
		return web.Do(http.MethodPost, "/auth/password/reset", map[string]string{"email": email, "code": code, "password": pw}, "")
	}

	e.Advance(2 * time.Minute)
	web.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "passwordReset", "email": "ravi@example.com"}, apptest.Key()).
		Must(t, http.StatusNoContent)
	code := e.Mail.Code("ravi@example.com")
	sent := len(e.Mail.Sent)
	web.Do(http.MethodPost, "/auth/email/otp", map[string]any{"purpose": "passwordReset", "email": "nobody@example.com"}, apptest.Key()).
		Must(t, http.StatusNoContent)
	if len(e.Mail.Sent) != sent {
		t.Fatal("a reset code was emailed to an address with no account")
	}
	strong := "Monsoon-Lake-2026"
	if r := reset("not-an-email", code, strong); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("bad email: %s", r.Raw)
	}
	for _, weak := range []string{"short", "password123", "ravi-2026-x"} {
		if r := reset("ravi@example.com", code, weak); r.Code() != "WEAK_PASSWORD" {
			t.Errorf("weak password %q: %s", weak, r.Raw)
		}
	}
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	if r := reset("ravi@example.com", wrong, strong); r.Code() != "INVALID_CODE" {
		t.Fatalf("wrong code: %s", r.Raw)
	}
	reset("ravi@example.com", code, strong).Must(t, http.StatusNoContent)
	if r := u.Do(http.MethodGet, "/me", nil, ""); r.Status != http.StatusUnauthorized {
		t.Fatalf("old session survived a reset: %s", r.Raw)
	}
	if r := reset("ravi@example.com", code, strong); r.Code() != "INVALID_CODE" {
		t.Fatalf("a reset code used twice: %s", r.Raw)
	}
	in := web.Do(http.MethodPost, "/auth/password/login", map[string]string{"email": "ravi@example.com", "password": strong}, "").Must(t, http.StatusOK)
	u.Access, _ = in.Body["accessToken"].(string)
	u.Refresh, _ = in.Body["refreshToken"].(string)

	// Preferences: every type on by default; unknown and repeated types dropped.
	prefs := u.Do(http.MethodGet, "/me/notifications", nil, "").Must(t, http.StatusOK)
	if n := len(prefs.Body["enabled"].([]any)); n < 3 || prefs.Body["promotional"] != false {
		t.Fatalf("default preferences: %s", prefs.Raw)
	}
	first := prefs.Body["enabled"].([]any)[0].(string)
	saved := u.Do(http.MethodPatch, "/me/notifications", map[string]any{"enabled": []string{first, first, "spam"}, "promotional": true}, "").
		Must(t, http.StatusOK)
	if got := saved.Body["enabled"].([]any); len(got) != 1 || got[0] != first || saved.Body["promotional"] != true {
		t.Fatalf("saved preferences: %s", saved.Raw)
	}
	if r := u.Do(http.MethodGet, "/me/notifications", nil, "").Must(t, http.StatusOK); len(r.Body["enabled"].([]any)) != 1 {
		t.Fatalf("preferences not kept: %s", r.Raw)
	}
	if r := u.Do(http.MethodPatch, "/me/notifications", map[string]any{"enabled": []string{}}, "").Must(t, http.StatusOK); len(r.Body["enabled"].([]any)) != 0 {
		t.Fatalf("everything off: %s", r.Raw)
	}
}

// TestPushTokenBelongsToOneSession covers two people using one phone. The
// first signs out while offline, so the server still has their session and
// the phone's push token; the second signs in on the same phone. From then
// on the token belongs to the second session only.
//
// Before, both sessions kept it, and the first person's notifications (new
// leads, plan and payment notices) went on arriving on the second's phone.
func TestPushTokenBelongsToOneSession(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	first := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	second := signUp(t, e, "tenant", "omar@example.com", "Omar Khan")
	register := func(c *apptest.Client, token string) {
		t.Helper()
		c.Do(http.MethodPost, "/me/devices", map[string]string{"pushToken": token, "platform": "android"}, "").Must(t, http.StatusNoContent)
	}
	holders := func(token string) []string {
		t.Helper()
		rows, err := e.App.D.Pool.Query(ctx, `SELECT u.email FROM profile.devices d JOIN identity.users u ON u.id = d.user_id
			WHERE d.push_token = $1 ORDER BY u.email`, token)
		if err != nil {
			t.Fatal(err)
		}
		emails, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return emails
	}
	register(first, "phone-1")
	register(second, "phone-1")
	if got := holders("phone-1"); len(got) != 1 || got[0] != "omar@example.com" {
		t.Fatalf("the phone's token belongs to %v, want the last sign-in only", got)
	}
	// A session's own token is replaced, and another phone is untouched.
	register(first, "phone-2")
	register(second, "phone-1")
	if a, b := holders("phone-1"), holders("phone-2"); len(a) != 1 || len(b) != 1 || a[0] != "omar@example.com" || b[0] != "tara@example.com" {
		t.Fatalf("tokens: phone-1 %v, phone-2 %v", a, b)
	}
}

// TestCodeRequestIsRetriedAfterAFailedSend covers the app trying a code
// request again, with the same idempotency key, after the mail provider
// failed: the code is sent on the second try.
//
// Before, the key was kept from the failed try, so the second try answered
// "sent" and no code ever arrived.
func TestCodeRequestIsRetriedAfterAFailedSend(t *testing.T) {
	e := apptest.New(t)
	signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	e.Advance(2 * time.Minute)
	c := e.Client("/v1")
	key := apptest.Key()
	form := map[string]any{"purpose": "signIn", "email": "tara@example.com"}
	sent := len(e.Mail.Sent)
	e.Mail.Down = true
	if r := c.Do(http.MethodPost, "/auth/email/otp", form, key); r.Status < 500 {
		t.Fatalf("code request while mail is down: %d %s", r.Status, r.Raw)
	}
	e.Mail.Down = false
	e.Advance(2 * time.Minute)
	c.Do(http.MethodPost, "/auth/email/otp", form, key).Must(t, http.StatusNoContent)
	if len(e.Mail.Sent) != sent+1 {
		t.Fatalf("%d emails after the second try, want the code", len(e.Mail.Sent)-sent)
	}
	// The same key again is the same request: answered, and not sent twice.
	c.Do(http.MethodPost, "/auth/email/otp", form, key).Must(t, http.StatusNoContent)
	if len(e.Mail.Sent) != sent+1 {
		t.Fatalf("%d emails after a repeat of the request, want one", len(e.Mail.Sent)-sent)
	}
}
