package app_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/billing"
	"bricksmela/backend/internal/providers/jwt"
	"bricksmela/backend/internal/providers/payments"
)

// fakePlay stands in for the Google Play Developer API: purchases by token,
// and the acknowledgements received.
type fakePlay struct {
	mu       sync.Mutex
	products map[string]map[string]any // token -> productpurchase
	subs     map[string]map[string]any // token -> subscriptionsv2
	acks     []string
	ackDown  bool // Google refuses acknowledgements (an outage)
	cancels  []string
}

func newFakePlay(t *testing.T) (*fakePlay, *httptest.Server) {
	f := &fakePlay{products: map[string]map[string]any{}, subs: map[string]map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer play-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/applications/com.bricksmela.app")
		token := path[strings.LastIndex(path, "/")+1:]
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(path, ":acknowledge"):
			if f.ackDown {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			token = strings.TrimSuffix(token, ":acknowledge")
			f.acks = append(f.acks, token)
			if p, ok := f.products[token]; ok {
				p["acknowledgementState"] = 1
			}
			if s, ok := f.subs[token]; ok {
				s["acknowledgementState"] = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
			}
			_, _ = w.Write([]byte("{}"))
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/purchases/subscriptionsv2/tokens/") && strings.HasSuffix(path, ":cancel"):
			var in struct {
				Context struct {
					Type string `json:"cancellationType"`
				} `json:"cancellationContext"`
			}
			token = strings.TrimSuffix(token, ":cancel")
			sub, ok := f.subs[token]
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Context.Type != "USER_REQUESTED_STOP_RENEWALS" || !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.cancels = append(f.cancels, token)
			sub["lineItems"].([]map[string]any)[0]["autoRenewingPlan"] = map[string]any{"autoRenewEnabled": false}
			_, _ = w.Write([]byte("{}"))
		case strings.HasPrefix(path, "/purchases/products/"):
			p, ok := f.products[token]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(p)
		case strings.HasPrefix(path, "/purchases/subscriptionsv2/tokens/"):
			s, ok := f.subs[token]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(s)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakePlay) product(token string, state int, orderID, account string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.products[token] = map[string]any{"orderId": orderID, "purchaseState": state, "acknowledgementState": 0,
		"obfuscatedExternalAccountId": account}
}

func (f *fakePlay) acked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.acks...)
}

// sign makes an RS256 token with the test key for any claims.
func (g googleKeys) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	enc := base64.RawURLEncoding
	h, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "test"})
	c, _ := json.Marshal(claims)
	unsigned := enc.EncodeToString(h) + "." + enc.EncodeToString(c)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return unsigned + "." + enc.EncodeToString(sig)
}

// TestGooglePlayPurchases covers section 4.6 for Google Play: a purchase is
// verified with Google (never trusted from the app), acknowledged, settled
// once, bound to its order, and ended by a verified refund notification.
func TestGooglePlayPurchases(t *testing.T) {
	e := apptest.New(t)
	play, srv := newFakePlay(t)
	e.App.D.Play = &payments.Play{PackageName: "com.bricksmela.app", BaseURL: srv.URL, Client: srv.Client(),
		Tokens: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "play-token"})}
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	super.c.Do(http.MethodPost, "/prices/tenant30/providers", map[string]any{"playProductId": "tenant_30_days", "totp": super.totp(e)}, "").
		Must(t, http.StatusNoContent)
	super.c.Do(http.MethodPost, "/prices/tenant30/play-synced", map[string]any{"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)

	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	order := func(c *apptest.Client) string {
		o := c.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant30", "channel": "googlePlay"}, apptest.Key()).Must(t, http.StatusOK)
		if o.Body["playProductId"] != "tenant_30_days" || o.Body["state"] != "pending" {
			t.Fatalf("Play order: %s", o.Raw)
		}
		return o.Body["id"].(string)
	}
	confirm := func(c *apptest.Client, id, token string) *apptest.Response {
		return c.Do(http.MethodPost, "/orders/"+id+"/confirm", map[string]any{"playPurchaseToken": token}, "confirm-"+id+token)
	}
	id := order(tenant)

	// Not yet paid (pending at Google), or unknown to Google: still pending.
	play.product("tok-1", 2, "", id)
	if r := confirm(tenant, id, "tok-1").Must(t, http.StatusOK); r.Body["state"] != "pending" {
		t.Fatalf("pending purchase settled: %s", r.Raw)
	}
	if r := confirm(tenant, id, "tok-unknown").Must(t, http.StatusOK); r.Body["state"] != "pending" {
		t.Fatalf("unknown token settled: %s", r.Raw)
	}
	// A purchase made for another account is refused.
	play.product("tok-other", 0, "GPA.9", "someone-else")
	if r := confirm(tenant, id, "tok-other"); r.Code() != "VALIDATION_ERROR" {
		t.Fatalf("another account's purchase: %s", r.Raw)
	}
	// Paid: settled once and acknowledged.
	play.product("tok-1", 0, "GPA.1", id)
	if r := confirm(tenant, id, "tok-1").Must(t, http.StatusOK); r.Body["state"] != "success" {
		t.Fatalf("paid purchase: %s", r.Raw)
	}
	confirm(tenant, id, "tok-1").Must(t, http.StatusOK)
	// The acknowledgement is a job of its own, written with the settlement:
	// Google refunds a purchase not acknowledged within three days, so an
	// outage at Google must not lose it.
	if n := e.Jobs("billing.playAcknowledge"); n != 1 {
		t.Fatalf("%d acknowledgement jobs for one settled purchase", n)
	}
	_, _, runners := e.App.Workers()
	ackJob, _ := json.Marshal(billing.PlayAcknowledgeArgs{OrderID: id, Token: "tok-1"})
	play.mu.Lock()
	play.ackDown = true
	play.mu.Unlock()
	if err := runners["billing.playAcknowledge"](context.Background(), ackJob); err == nil {
		t.Fatal("a refused acknowledgement was not reported, so it would never be tried again")
	}
	play.mu.Lock()
	play.ackDown = false
	play.mu.Unlock()
	if n := e.RunJobs("billing.playAcknowledge"); n != 1 {
		t.Fatalf("%d acknowledgement jobs ran", n)
	}
	// Run again (a retry whose first answer was lost): Google already has it.
	if err := runners["billing.playAcknowledge"](context.Background(), ackJob); err != nil {
		t.Fatal(err)
	}
	if acks := play.acked(); len(acks) != 1 || acks[0] != "tok-1" {
		t.Fatalf("acknowledgements: %v", acks)
	}
	ent := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)
	if ent["status"] != "active" || ent["planDays"].(float64) != 30 {
		t.Fatalf("Play plan: %v", ent)
	}

	// The same purchase token cannot pay for a second order.
	omar := signUp(t, e, "tenant", "omar@example.com", "Omar Khan")
	secondOrder := order(omar)
	play.mu.Lock()
	play.products["tok-1"]["obfuscatedExternalAccountId"] = ""
	play.mu.Unlock()
	if r := confirm(omar, secondOrder, "tok-1").Must(t, http.StatusOK); r.Body["state"] != "reconciliationRequired" {
		t.Fatalf("reused purchase token: %s", r.Raw)
	}

	// Real-time notifications: Pub/Sub push with a Google OIDC token.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g := googleKeys{key}
	verifier := jwt.NewVerifier("https://keys.test/certs", &http.Client{Transport: g}, nil)
	const audience = "https://api.bricksmela.com/v1/webhooks/google-play"
	e.App.D.Cfg.PlayRTDNAudience = audience
	e.App.D.Cfg.PlayRTDNServiceAccount = "rtdn@bricksmela.iam.gserviceaccount.com"
	t.Cleanup(func() { e.App.D.Cfg.PlayRTDNAudience, e.App.D.Cfg.PlayRTDNServiceAccount = "", "" })
	bearer := func(iss, aud, email string) string {
		now := time.Now()
		return g.sign(t, map[string]any{"iss": iss, "aud": aud, "email": email, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	}
	good := bearer("https://accounts.google.com", audience, "rtdn@bricksmela.iam.gserviceaccount.com")
	push := func(messageID string, n map[string]any) []byte {
		data, _ := json.Marshal(n)
		b, _ := json.Marshal(map[string]any{"message": map[string]any{"messageId": messageID, "data": base64.StdEncoding.EncodeToString(data)}})
		return b
	}
	notify := func(tok string, body []byte) error {
		return e.App.Billing.PlayWebhook(context.Background(), tok, body, verifier)
	}
	voided := push("m-1", map[string]any{"packageName": "com.bricksmela.app", "voidedPurchaseNotification": map[string]any{"purchaseToken": "tok-1"}})
	for name, tok := range map[string]string{
		"garbage":         "x.y.z",
		"wrong audience":  bearer("https://accounts.google.com", "https://evil.example.com", "rtdn@bricksmela.iam.gserviceaccount.com"),
		"wrong issuer":    bearer("https://evil.example.com", audience, "rtdn@bricksmela.iam.gserviceaccount.com"),
		"other sender":    bearer("accounts.google.com", audience, "attacker@gmail.com"),
		"no bearer token": "",
	} {
		if err := notify(tok, voided); err == nil {
			t.Errorf("%s: notification accepted", name)
		}
	}
	for name, body := range map[string][]byte{
		"not JSON":   []byte("{"),
		"not base64": []byte(`{"message":{"messageId":"m-x","data":"%%%"}}`),
	} {
		if err := notify(good, body); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Another app's notification is ignored.
	if err := notify(good, push("m-0", map[string]any{"packageName": "com.other.app",
		"voidedPurchaseNotification": map[string]any{"purchaseToken": "tok-1"}})); err != nil {
		t.Fatal(err)
	}
	if s := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)["status"]; s != "active" {
		t.Fatalf("another app's notification ended the plan: %v", s)
	}
	// A one-time purchase notification for a token the server has never
	// seen waits for the app's confirmation.
	if err := notify(good, push("m-2", map[string]any{"packageName": "com.bricksmela.app",
		"oneTimeProductNotification": map[string]any{"notificationType": 1, "purchaseToken": "tok-new"}})); err != nil {
		t.Fatal(err)
	}
	// A refund (voided purchase) ends the plan; the same message twice is one event.
	for range 2 {
		if err := notify(good, voided); err != nil {
			t.Fatal(err)
		}
	}
	if s := tenant.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"].(map[string]any)["status"]; s != "ended" {
		t.Fatalf("refunded Play purchase: %v", s)
	}
	var state string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT state FROM billing.orders WHERE id = $1`, id).Scan(&state); err != nil || state != "refunded" {
		t.Fatalf("refunded order: %s %v", state, err)
	}

	// Auto-renew on Google Play: each renewal is verified with Google and
	// extends the plan to the new expiry (end of that IST day), once.
	sara := signUp(t, e, "tenant", "sara@example.com", "Sara Das")
	so := sara.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant30", "channel": "googlePlay", "autoRenew": true}, apptest.Key()).
		Must(t, http.StatusOK)
	sid := so.Body["id"].(string)
	subscription := func(token, orderID, account, product string, d time.Duration) {
		play.mu.Lock()
		defer play.mu.Unlock()
		play.subs[token] = map[string]any{"latestOrderId": orderID, "subscriptionState": "SUBSCRIPTION_STATE_ACTIVE",
			"acknowledgementState": "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED", "externalAccountIdentifiers": map[string]any{"obfuscatedExternalAccountId": account},
			"lineItems": []map[string]any{{"productId": product, "expiryTime": e.Clock.Now().Add(d).Format(time.RFC3339),
				"autoRenewingPlan": map[string]any{"autoRenewEnabled": true}}}}
	}
	expiry := func(d time.Duration) { subscription("sub-9", "GPA.9", sid, "tenant_30_days", d) }
	// A subscription to another (cheaper) product, bought with this order's
	// account id by a modified app, never pays for this order.
	nina := signUp(t, e, "tenant", "nina@example.com", "Nina Roy")
	no := nina.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant30", "channel": "googlePlay", "autoRenew": true}, apptest.Key()).
		Must(t, http.StatusOK)
	nid := no.Body["id"].(string)
	subscription("sub-cheap", "GPA.8", nid, "tenant_7_days", 30*24*time.Hour)
	if r := confirm(nina, nid, "sub-cheap").Must(t, http.StatusOK); r.Body["state"] != "reconciliationRequired" {
		t.Fatalf("a subscription to another product paid for the order: %s", r.Raw)
	}
	if ent := nina.Do(http.MethodGet, "/me/subscriptions?audience=tenant", nil, "").Must(t, http.StatusOK).Body["entitlement"]; ent != nil {
		t.Fatalf("a subscription to another product gave a plan: %v", ent)
	}
	expiry(30 * 24 * time.Hour)
	if r := confirm(sara, sid, "sub-9").Must(t, http.StatusOK); r.Body["state"] != "success" {
		t.Fatalf("Play subscription: %s", r.Raw)
	}
	ends := func() time.Time {
		t.Helper()
		var at time.Time
		if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT ends_at FROM billing.entitlements WHERE user_id = $1`,
			userID(t, e, "sara@example.com")).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	first := ends()
	renewed := func(messageID string) {
		t.Helper()
		if err := notify(good, push(messageID, map[string]any{"packageName": "com.bricksmela.app",
			"subscriptionNotification": map[string]any{"notificationType": 2, "purchaseToken": "sub-9"}})); err != nil {
			t.Fatal(err)
		}
	}
	expiry(60 * 24 * time.Hour)
	renewed("m-r1")
	second := ends()
	ist, _ := time.LoadLocation("Asia/Kolkata")
	want := e.Clock.Now().Add(60 * 24 * time.Hour).In(ist)
	if second.In(ist).Format(time.DateOnly) != want.Format(time.DateOnly) || second.In(ist).Format("15:04:05") != "23:59:59" || !second.After(first) {
		t.Fatalf("renewed plan ends %v (was %v), want the end of %s IST", second, first, want.Format(time.DateOnly))
	}
	// A repeated or out-of-date notification never moves the end date.
	renewed("m-r1")
	renewed("m-r2")
	expiry(10 * 24 * time.Hour)
	renewed("m-r3")
	if ends() != second {
		t.Fatalf("a repeated or older renewal moved the end: %v, want %v", ends(), second)
	}

	// The subscription expires at Google (notification 13): no money came
	// back, so the order is not marked refunded and the paid period runs to
	// its end; it only stops renewing.
	if err := notify(good, push("m-x1", map[string]any{"packageName": "com.bricksmela.app",
		"subscriptionNotification": map[string]any{"notificationType": 13, "purchaseToken": "sub-9"}})); err != nil {
		t.Fatal(err)
	}
	var renews bool
	var entStatus string
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT o.state, n.status, n.auto_renew FROM billing.orders o
		JOIN billing.entitlements n ON n.user_id = o.user_id WHERE o.id = $1`, sid).Scan(&state, &entStatus, &renews); err != nil {
		t.Fatal(err)
	}
	if state != "success" || entStatus != "active" || renews || ends() != second {
		t.Fatalf("expired Play subscription: order %s, plan %s, renews %v, ends %v", state, entStatus, renews, ends())
	}

	// Google's first period can be longer than the plan's days (a month of
	// 31 days): the plan runs to the day Google has it paid up to.
	lina := signUp(t, e, "tenant", "lina@example.com", "Lina Bose")
	lid := lina.Do(http.MethodPost, "/orders", map[string]any{"planCode": "tenant30", "channel": "googlePlay", "autoRenew": true}, apptest.Key()).
		Must(t, http.StatusOK).Body["id"].(string)
	subscription("sub-31", "GPA.31", lid, "tenant_30_days", 31*24*time.Hour)
	if r := confirm(lina, lid, "sub-31").Must(t, http.StatusOK); r.Body["state"] != "success" {
		t.Fatalf("Play subscription: %s", r.Raw)
	}
	var paidUntil time.Time
	if err := e.App.D.Pool.QueryRow(context.Background(), `SELECT ends_at FROM billing.entitlements WHERE user_id = $1`,
		userID(t, e, "lina@example.com")).Scan(&paidUntil); err != nil {
		t.Fatal(err)
	}
	if got, want := paidUntil.In(ist).Format(time.DateOnly), e.Clock.Now().Add(31*24*time.Hour).In(ist).Format(time.DateOnly); got != want {
		t.Fatalf("the plan ends on %s, Google has it paid up to %s", got, want)
	}

	// Turning auto-renew off is passed to Google, which takes the payments.
	// Before, it was only noted here, and Google went on charging.
	off := lina.Do(http.MethodPatch, "/me/subscriptions", map[string]any{"audience": "tenant", "autoRenew": false}, "").Must(t, http.StatusOK)
	play.mu.Lock()
	cancels := append([]string(nil), play.cancels...)
	play.mu.Unlock()
	if len(cancels) != 1 || cancels[0] != "sub-31" || off.Body["entitlement"].(map[string]any)["autoRenew"] != false {
		t.Fatalf("auto-renew off: cancelled at Google %v, answer %s", cancels, off.Raw)
	}
}

// buyOnPlay sells the plan on Google Play and pays for it there: the buyer
// needs no phone number, unlike an online payment.
func buyOnPlay(t *testing.T, e *apptest.Env, c *apptest.Client, plan string) {
	t.Helper()
	play, srv := newFakePlay(t)
	e.App.D.Play = &payments.Play{PackageName: "com.bricksmela.app", BaseURL: srv.URL, Client: srv.Client(),
		Tokens: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "play-token"})}
	super := staff(t, e, "play-admin@bricksmela.com", "Play Admin", true, nil)
	super.c.Do(http.MethodPost, "/prices/"+plan+"/providers", map[string]any{"playProductId": plan + "_play", "totp": super.totp(e)}, "").
		Must(t, http.StatusNoContent)
	super.c.Do(http.MethodPost, "/prices/"+plan+"/play-synced", map[string]any{"totp": super.totp(e)}, "").Must(t, http.StatusNoContent)
	o := c.Do(http.MethodPost, "/orders", map[string]any{"planCode": plan, "channel": "googlePlay"}, apptest.Key()).Must(t, http.StatusOK)
	id := o.Body["id"].(string)
	play.product("tok-"+id, 0, "GPA."+id, id)
	if r := c.Do(http.MethodPost, "/orders/"+id+"/confirm", map[string]any{"playPurchaseToken": "tok-" + id}, "confirm-"+id).
		Must(t, http.StatusOK); r.Body["state"] != "success" {
		t.Fatalf("Play purchase: %s", r.Raw)
	}
}
