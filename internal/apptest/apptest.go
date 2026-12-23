// Package apptest runs the whole API in tests: real PostgreSQL + PostGIS,
// an in-process Redis, a controllable clock, and test doubles for outside
// services (email, WhatsApp, push, object storage, the payment gateways).
// Jobs run when a test asks, so every step is deterministic. Imported by
// tests only.
package apptest

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"bricksmela/backend/internal/app"
	"bricksmela/backend/internal/platform/config"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/providers/kyc"
	"bricksmela/backend/internal/providers/messaging"
	"bricksmela/backend/internal/providers/objectstore"
	"bricksmela/backend/internal/providers/payments"
	"bricksmela/backend/internal/providers/safety"
	"bricksmela/backend/internal/testsupport"
)

// Env is one running API.
type Env struct {
	T      testing.TB
	App    *app.App
	Server *httptest.Server
	Clock  *Clock
	Mail   *Mail
	WA     *WhatsApp
	Push   *Push
	Store  *Store
	Pay    *Razorpay
	// Cashfree is a local stand-in for the Cashfree PG API: the active
	// gateway unless a test calls UseGateway.
	Cashfree *Cashfree
	gateways []payments.Gateway
	// Texts is a local stand-in for the MSG91 Flow API and the WhatsApp
	// Cloud API templates; the real clients send to it.
	Texts *Texts
	// Setu is a local stand-in for the Setu DigiLocker API.
	Setu *Setu
	// Safety is a local stand-in for the photo safety service.
	Safety *Safety
	// MayFail lists job kinds a test expects to fail (River would retry
	// them); their failures are recorded in Failed instead of failing.
	MayFail map[string]bool
	Failed  []string

	redis *miniredis.Miniredis
}

// StopRedis makes Redis unreachable, as in a Redis outage.
func (e *Env) StopRedis() { e.redis.Close() }

// Advance moves the clock (and Redis expiry with it) forward.
func (e *Env) Advance(d time.Duration) {
	e.Clock.Advance(d)
	e.redis.FastForward(d)
	e.redis.SetTime(e.Clock.Now())
}

// Clock is a settable clock.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

// Now is the time the clock shows.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func key(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// New starts the API over a fresh database.
func New(t testing.TB) *Env {
	t.Helper()
	pool := testsupport.DB(t)
	clock := &Clock{now: time.Date(2026, 11, 2, 4, 30, 0, 0, time.UTC)} // 10 am IST
	store, redis := testsupport.Redis(t, clock.Now)
	cfg := &config.Config{ // #nosec G101 -- throwaway values for the test server only
		Env: config.Test, TokenSeed: key(32), FieldKey: key(32), IndexKey: key(32),
		AccessTokenTTL: 15 * time.Minute, RefreshTokenTTL: 30 * 24 * time.Hour, StaffSessionTTL: 8 * time.Hour,
		PhotoURLTTL: 10 * time.Minute, CDNBaseURL: "https://cdn.test", PublicBaseURL: "https://api.test", SupportEmailSecret: "test-email-secret",
		R2PublicBucket: "public", R2PrivateBucket: "private", R2UploadBucket: "uploads",
		PlayPackageName: "com.bricksmela.app", TrustCloudflare: true, RazorpayKeyID: "rzp_test_key", RazorpayKeySecret: "rzp_secret",
		RazorpayWebhookSecret: "whsec",
	}
	ctx := context.Background()
	d, err := app.Deps(ctx, cfg, pool, store, clock.Now)
	if err != nil {
		t.Fatalf("deps: %v", err)
	}
	e := &Env{T: t, Clock: clock, redis: redis, Mail: &Mail{}, WA: &WhatsApp{codes: map[string]string{}}, Push: &Push{},
		Store: &Store{objects: map[string][]byte{}}}
	e.Pay = newRazorpay(t)
	e.Cashfree = newCashfree(t)
	e.Texts = newTexts(t)
	e.Setu = newSetu(t)
	e.Safety = newSafety(t)
	d.Safety = &safety.Service{URL: e.Safety.server.URL}
	d.KYC = &kyc.Setu{BaseURL: e.Setu.server.URL, ClientID: "cid", ClientSecret: "csecret", ProductInstanceID: "pid"}
	// The stand-ins are called through circuit breakers, as the real
	// services are in production.
	sms := &messaging.MSG91{AuthKey: "msg91-key", OTPTemplateID: "otp-template", BaseURL: e.Texts.server.URL,
		Client: d.Breakers.Client("msg91", app.ProviderTimeout)}
	d.SMS, d.SMSTexts = sms, sms
	waTexts := &messaging.WhatsApp{PhoneNumberID: "wa-number", Token: "wa-token", Template: "wa-otp", Language: "en",
		BaseURL: e.Texts.server.URL, Client: d.Breakers.Client("whatsapp", app.ProviderTimeout)}
	d.WhatsAppTexts, d.WhatsAppDocs = waTexts, waTexts
	d.Mail, d.WhatsApp, d.Push, d.Objects = e.Mail, e.WA, e.Push, e.Store
	// Cashfree takes new payments, as in production; Razorpay stays
	// registered for what it already holds.
	e.gateways = []payments.Gateway{
		&payments.Razorpay{KeyID: cfg.RazorpayKeyID, KeySecret: cfg.RazorpayKeySecret,
			WebhookSecret: cfg.RazorpayWebhookSecret, BaseURL: e.Pay.server.URL, Client: d.Breakers.Client("razorpay", app.PaymentTimeout)},
		&payments.Cashfree{AppID: "cf_app", SecretKey: "cf_secret", BaseURL: e.Cashfree.server.URL,
			Client: d.Breakers.Client("cashfree", app.PaymentTimeout)},
	}
	d.Gateways = payments.NewGateways("cashfree", e.gateways...)
	a, err := app.New(ctx, d)
	if err != nil {
		t.Fatalf("app: %v", err)
	}
	e.App = a
	e.Server = httptest.NewServer(a.Handler())
	t.Cleanup(e.Server.Close)
	return e
}

// Jobs

// UseGateway makes another gateway take new payments, as BM_PAYMENT_GATEWAY
// does (the move from Cashfree to Razorpay).
func (e *Env) UseGateway(name string) {
	e.App.D.Gateways = payments.NewGateways(name, e.gateways...)
}

// RunJobs works every due job of the given kinds, in order, until none is
// left; kinds empty means all. Returns how many ran. River stamps jobs
// without a schedule with the wall clock, so those count as due at once;
// jobs scheduled by the application follow the test clock.
func (e *Env) RunJobs(kinds ...string) int {
	e.T.Helper()
	ctx := context.Background()
	_, _, runners := e.App.Workers()
	ran := 0
	for range 200 {
		var id int64
		var kind string
		var args []byte
		err := e.App.D.Pool.QueryRow(ctx, `SELECT id, kind, args FROM river_job WHERE state IN ('available', 'scheduled', 'retryable')
			AND (scheduled_at <= $1 OR abs(extract(epoch FROM scheduled_at - created_at)) < 2)
			AND (coalesce(cardinality($2::text[]), 0) = 0 OR kind = ANY ($2)) ORDER BY id LIMIT 1`,
			e.Clock.Now(), kinds).Scan(&id, &kind, &args)
		if err != nil {
			return ran
		}
		if _, err := e.App.D.Pool.Exec(ctx, `DELETE FROM river_job WHERE id = $1`, id); err != nil {
			e.T.Fatalf("job %s: %v", kind, err)
		}
		run, ok := runners[kind]
		if !ok {
			e.T.Fatalf("no worker for job %s", kind)
		}
		if err := run(ctx, args); err != nil {
			var snooze *river.JobSnoozeError
			if errors.As(err, &snooze) {
				continue
			}
			if e.MayFail[kind] {
				e.Failed = append(e.Failed, kind)
				continue
			}
			e.T.Fatalf("job %s failed: %v", kind, err)
		}
		ran++
	}
	return ran
}

// Periodic runs a scheduled job now (the worker's periodic schedule is not
// running in tests), then any jobs it queued.
func (e *Env) Periodic(args river.JobArgs) {
	e.T.Helper()
	_, _, runners := e.App.Workers()
	raw, _ := json.Marshal(args)
	if err := runners[args.Kind()](context.Background(), raw); err != nil {
		e.T.Fatalf("periodic %s: %v", args.Kind(), err)
	}
	e.RunJobs()
}

// Jobs counts waiting jobs of a kind.
func (e *Env) Jobs(kind string) int {
	var n int
	_ = e.App.D.Pool.QueryRow(context.Background(), `SELECT count(*) FROM river_job WHERE kind = $1 AND state IN ('available', 'scheduled', 'retryable')`, kind).Scan(&n)
	return n
}

// HTTP

// Client calls the API as one user.
type Client struct {
	e       *Env
	Prefix  string
	Access  string
	Refresh string
	Device  string
	Browser bool
	// IP is the address the request is seen to come from (the header
	// Cloudflare sets); empty for the test server's own.
	IP string
}

// Client makes a client for /v1 (or /admin/v1).
func (e *Env) Client(prefix string) *Client {
	return &Client{e: e, Prefix: prefix, Device: hex.EncodeToString(key(8))}
}

// Response is a decoded answer.
type Response struct {
	Status int
	Body   map[string]any
	Raw    []byte
	Header http.Header
}

// Code is the error code, if any.
func (r *Response) Code() string {
	if e, ok := r.Body["error"].(map[string]any); ok {
		c, _ := e["code"].(string)
		return c
	}
	return ""
}

// Do sends a JSON request; idem adds an Idempotency-Key. Like the app, an
// expired access token is refreshed once and the request retried.
func (c *Client) Do(method, path string, body any, idem string) *Response {
	c.e.T.Helper()
	res := c.do(method, path, body, idem)
	if res.Status == http.StatusUnauthorized && c.Refresh != "" && !strings.HasPrefix(path, "/auth/") {
		r := c.do(http.MethodPost, "/auth/refresh", map[string]string{"refreshToken": c.Refresh}, "")
		if r.Status == http.StatusOK {
			c.Access, _ = r.Body["accessToken"].(string)
			c.Refresh, _ = r.Body["refreshToken"].(string)
			return c.do(method, path, body, idem)
		}
	}
	return res
}

func (c *Client) do(method, path string, body any, idem string) *Response {
	c.e.T.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.e.T.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.e.Server.URL+c.Prefix+path, rd)
	if err != nil {
		c.e.T.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Device-Id", c.Device)
	req.Header.Set("X-Client-Version", "1.0.0+1")
	if c.Browser {
		req.Header.Set("User-Agent", "Mozilla/5.0 test")
	}
	if c.IP != "" {
		req.Header.Set("CF-Connecting-IP", c.IP)
	}
	if c.Access != "" {
		req.Header.Set("Authorization", "Bearer "+c.Access)
	}
	if idem != "" {
		req.Header.Set("Idempotency-Key", idem)
	}
	res, err := c.e.Server.Client().Do(req)
	if err != nil {
		c.e.T.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := &Response{Status: res.StatusCode, Raw: raw, Header: res.Header, Body: map[string]any{}}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

// Must fails the test unless the status matches.
func (r *Response) Must(t testing.TB, status int) *Response {
	t.Helper()
	if r.Status != status {
		t.Fatalf("status %d, want %d: %s", r.Status, status, r.Raw)
	}
	return r
}

// Key makes an idempotency key.
func Key() string { return hex.EncodeToString(key(16)) }

// Doubles

// Mail records sent email.
type Mail struct {
	mu   sync.Mutex
	Sent []messaging.Email
	// Down makes every send fail, as when the mail provider is unreachable.
	Down bool
}

func (m *Mail) Send(_ context.Context, e messaging.Email) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Down {
		return errors.New("mail provider unreachable")
	}
	m.Sent = append(m.Sent, e)
	return nil
}

var codeRe = regexp.MustCompile(`\b[0-9]{6}\b`)

// Count is how many emails were sent with a subject containing text.
func (m *Mail) Count(text string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, e := range m.Sent {
		if strings.Contains(e.Subject, text) {
			n++
		}
	}
	return n
}

// Code is the last code emailed to an address.
func (m *Mail) Code(to string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.Sent) - 1; i >= 0; i-- {
		if m.Sent[i].To == to {
			if c := codeRe.FindString(m.Sent[i].Text); c != "" {
				return c
			}
		}
	}
	return ""
}

// WhatsApp records codes sent to numbers.
type WhatsApp struct {
	mu    sync.Mutex
	codes map[string]string
}

func (w *WhatsApp) SendCode(_ context.Context, to, code string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.codes[to] = code
	return nil
}

// Code is the last code sent to a number.
func (w *WhatsApp) Code(to string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.codes[to]
}

// Set changes a setting as a Super Admin would (saved, then reloaded).
func (e *Env) Set(key string, v any) {
	e.T.Helper()
	ctx := context.Background()
	err := db.Tx(ctx, e.App.D.Pool, func(tx pgx.Tx) error {
		// updated_by records a staff ID; tests change settings as a placeholder one.
		_, err := e.App.D.Settings.Save(ctx, tx, key, v, "00000000-0000-7000-8000-000000000001", e.Clock.Now())
		return err
	})
	if err == nil {
		err = e.App.D.Settings.Load(ctx)
	}
	if err != nil {
		e.T.Fatalf("set %s: %v", key, err)
	}
}

// Safety fakes the photo safety service. It checks the request layout the
// real service expects (model input, then the photo, as packed RGB) and
// answers with Next. Down makes it fail like an unreachable service.
type Safety struct {
	server *httptest.Server
	mu     sync.Mutex
	Next   safety.Result
	Down   bool
	Calls  int
}

func newSafety(t testing.TB) *Safety {
	x := &Safety{}
	x.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		x.mu.Lock()
		defer x.mu.Unlock()
		x.Calls++
		if x.Down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		width, _ := strconv.Atoi(r.URL.Query().Get("w"))
		height, _ := strconv.Atoi(r.URL.Query().Get("h"))
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/check" || width <= 0 || height <= 0 ||
			len(body) != safety.ModelSide*safety.ModelSide*3+width*height*3 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(x.Next)
	}))
	t.Cleanup(x.server.Close)
	return x
}

// Set changes the next answer and whether the service is down.
func (x *Safety) Set(next safety.Result, down bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.Next, x.Down = next, down
}

// Setu fakes the Setu DigiLocker API: requests, consent, the e-Aadhaar
// (with fields that must never be stored) and revocation.
type Setu struct {
	server  *httptest.Server
	mu      sync.Mutex
	next    int
	aadhaar map[string]string // request ID -> Aadhaar name once consented
	Revoked []string
}

func newSetu(t testing.TB) *Setu {
	x := &Setu{aadhaar: map[string]string{}}
	x.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-client-id") != "cid" || r.Header.Get("x-client-secret") != "csecret" ||
			r.Header.Get("x-product-instance-id") != "pid" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		x.mu.Lock()
		defer x.mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/api/digilocker/")
		parts := strings.Split(path, "/")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && path == "":
			var in map[string]string
			if json.NewDecoder(r.Body).Decode(&in) != nil || !strings.HasPrefix(in["redirectUrl"], "http") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			x.next++
			id := fmt.Sprintf("ea31e1e6-96eb-4e56-a355-%012d", x.next)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "status": "unauthenticated",
				"url": "https://digilocker.test/login/" + id, "validUpto": "2099-01-01T00:00:00+05:30"})
		case len(parts) == 2 && parts[1] == "status":
			status := "unauthenticated"
			if _, ok := x.aadhaar[parts[0]]; ok {
				status = "authenticated"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": parts[0], "status": status, "digilockerUserDetails": map[string]any{}})
		case len(parts) == 2 && parts[1] == "aadhaar":
			name, ok := x.aadhaar[parts[0]]
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": parts[0], "status": "complete", "aadhaar": map[string]any{
				"name": name, "dateOfBirth": "01-01-1990", "gender": "M", "maskedNumber": "xxxx-xxxx-1234",
				"address": map[string]string{"house": "12", "pin": "700091"}, "photo": "BASE64PHOTO"}})
		case len(parts) == 2 && parts[1] == "revoke":
			x.Revoked = append(x.Revoked, parts[0])
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(x.server.Close)
	return x
}

// Consent makes the user consent in DigiLocker with this Aadhaar name.
func (x *Setu) Consent(requestID, aadhaarName string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.aadhaar[requestID] = aadhaarName
}

// Text is one message the fake providers accepted.
type Text struct {
	Channel  string // sms, whatsapp
	To       string
	Template string
	Vars     map[string]string // SMS: VAR1.. or the OTP variable; WhatsApp: "1", "2", ...
	// Document is the file a WhatsApp template's header carried (its name),
	// with its bytes in DocumentData.
	Document     string
	DocumentData []byte
}

// Texts fakes the MSG91 Flow API (/flow) and the WhatsApp Cloud API
// (/{phone-number-id}/messages), checking credentials and request shape.
// Numbers ending in 0000 are refused as MSG91 does for an invalid number.
type Texts struct {
	server *httptest.Server
	mu     sync.Mutex
	Sent   []Text
	media  map[string][]byte
}

func newTexts(t testing.TB) *Texts {
	x := &Texts{media: map[string][]byte{}}
	x.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// WhatsApp media upload (multipart): the file is kept under an ID.
		if r.URL.Path == "/wa-number/media" {
			r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
			// #nosec G120 -- the body is capped at 10 MB just above
			if r.Header.Get("Authorization") != "Bearer wa-token" || r.ParseMultipartForm(10<<20) != nil ||
				r.FormValue("messaging_product") != "whatsapp" || r.FormValue("type") != "application/pdf" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(f)
			x.mu.Lock()
			id := fmt.Sprintf("media-%d", len(x.media)+1)
			x.media[id] = data
			x.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id})
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch {
		case r.URL.Path == "/flow":
			if r.Header.Get("authkey") != "msg91-key" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"type":"error","message":"Authentication failure"}`))
				return
			}
			recipients, _ := body["recipients"].([]any)
			tpl, _ := body["template_id"].(string)
			if len(recipients) != 1 || tpl == "" || body["short_url"] != "0" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rc := recipients[0].(map[string]any)
			to, _ := rc["mobiles"].(string)
			if strings.HasSuffix(to, "0000") {
				_, _ = w.Write([]byte(`{"type":"error","message":"Invalid mobile number"}`))
				return
			}
			vars := map[string]string{}
			for k, v := range rc {
				if k != "mobiles" {
					vars[k], _ = v.(string)
				}
			}
			x.add(Text{Channel: "sms", To: to, Template: tpl, Vars: vars})
			_, _ = w.Write([]byte(`{"type":"success","message":"3763646c3058373530393134"}`))
		case r.URL.Path == "/wa-number/messages":
			if r.Header.Get("Authorization") != "Bearer wa-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			tpl, _ := body["template"].(map[string]any)
			name, _ := tpl["name"].(string)
			to, _ := body["to"].(string)
			vars := map[string]string{}
			msg := Text{Channel: "whatsapp", To: to, Template: name, Vars: vars}
			comps, _ := tpl["components"].([]any)
			for _, c := range comps {
				cm := c.(map[string]any)
				params, _ := cm["parameters"].([]any)
				switch cm["type"] {
				case "header":
					for _, p := range params {
						doc, _ := p.(map[string]any)["document"].(map[string]any)
						id, _ := doc["id"].(string)
						x.mu.Lock()
						data, ok := x.media[id]
						x.mu.Unlock()
						if !ok {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						msg.Document, _ = doc["filename"].(string)
						msg.DocumentData = data
					}
				case "body":
					for i, p := range params {
						vars[strconv.Itoa(i+1)], _ = p.(map[string]any)["text"].(string)
					}
				}
			}
			x.add(msg)
			_, _ = w.Write([]byte(`{"messaging_product":"whatsapp","messages":[{"id":"wamid.1"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(x.server.Close)
	return x
}

func (x *Texts) add(m Text) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.Sent = append(x.Sent, m)
}

// SMSCode is the last one-time code sent by SMS to a number (91XXXXXXXXXX).
func (x *Texts) SMSCode(to string) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	for i := len(x.Sent) - 1; i >= 0; i-- {
		if m := x.Sent[i]; m.Channel == "sms" && m.To == to && m.Template == "otp-template" {
			return m.Vars["otp"]
		}
	}
	return ""
}

// Of returns the messages sent on a channel.
func (x *Texts) Of(channel string) []Text {
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []Text
	for _, m := range x.Sent {
		if m.Channel == channel {
			out = append(out, m)
		}
	}
	return out
}

// Push records pushes.
type Push struct {
	mu   sync.Mutex
	Sent []messaging.Push
	// FailToken is a device the push service cannot reach at present.
	FailToken string
}

func (p *Push) Send(_ context.Context, m messaging.Push) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.FailToken != "" && m.Token == p.FailToken {
		return errors.New("push service unreachable")
	}
	p.Sent = append(p.Sent, m)
	return nil
}

// Store is an in-memory object store.
type Store struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (s *Store) PresignPut(bucket, key, _ string, _ int64, _ time.Duration) (string, error) {
	return "https://r2.test/" + bucket + "/" + key + "?signed=put", nil
}

func (s *Store) PresignGet(bucket, key string, _ time.Duration) (string, error) {
	return "https://r2.test/" + bucket + "/" + key + "?signed=get", nil
}

func (s *Store) Get(_ context.Context, bucket, key string, max int64) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[bucket+"/"+key]
	if !ok {
		return nil, objectstore.ErrNotFound
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("too large")
	}
	return b, nil
}

func (s *Store) Put(_ context.Context, bucket, key, _ string, body []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[bucket+"/"+key] = append([]byte(nil), body...)
	return nil
}

func (s *Store) Delete(_ context.Context, bucket, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, bucket+"/"+key)
	return nil
}

// Has reports whether an object exists.
func (s *Store) Has(bucket, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[bucket+"/"+key]
	return ok
}

// Upload simulates the app's PUT to a signed upload URL.
func (s *Store) Upload(url string, body []byte) {
	path := strings.TrimPrefix(url, "https://r2.test/")
	path, _, _ = strings.Cut(path, "?")
	bucket, key, _ := strings.Cut(path, "/")
	_ = s.Put(context.Background(), bucket, key, "", body)
}

// rzpPayment is a payment as Razorpay's API returns it.
type rzpPayment struct {
	ID       string `json:"id"`
	OrderID  string `json:"order_id"`
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
	Status   string `json:"status"`
}

// Razorpay is a stand-in for the Razorpay API.
type Razorpay struct {
	server   *httptest.Server
	mu       sync.Mutex
	orders   map[string]int64
	payments map[string]rzpPayment
	// Refunds lists refund calls (paths); receipts are kept per payment so a
	// refund can be looked up by its reference, as on Razorpay.
	Refunds  []string
	receipts map[string][]map[string]string
	// Subscriptions lists the plan of each subscription created.
	Subscriptions []string
	// Cancelled lists subscriptions cancelled; Gone answers 400 for these
	// (already cancelled at Razorpay).
	Cancelled []string
	Gone      map[string]bool
	seq       int
}

func newRazorpay(t testing.TB) *Razorpay {
	r := &Razorpay{orders: map[string]int64{}, payments: map[string]rzpPayment{}, Gone: map[string]bool{},
		receipts: map[string][]map[string]string{}}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if u, p, ok := req.BasicAuth(); !ok || u != "rzp_test_key" || p != "rzp_secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/orders":
			r.seq++
			id := fmt.Sprintf("order_%d", r.seq)
			r.orders[id] = int64(body["amount"].(float64))
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/payments/") && strings.HasSuffix(req.URL.Path, "/refunds"):
			pay := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/payments/"), "/refunds")
			items := r.receipts[pay]
			if items == nil {
				items = []map[string]string{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/payments/"):
			p, ok := r.payments[strings.TrimPrefix(req.URL.Path, "/payments/")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(p)
		case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/orders/") && strings.HasSuffix(req.URL.Path, "/payments"):
			order := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/orders/"), "/payments")
			items := []rzpPayment{}
			for _, p := range r.payments {
				if p.OrderID == order {
					items = append(items, p)
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case req.Method == http.MethodPost && req.URL.Path == "/subscriptions":
			plan, _ := body["plan_id"].(string)
			if plan == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.seq++
			id := fmt.Sprintf("sub_%d", r.seq)
			r.Subscriptions = append(r.Subscriptions, plan)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "plan_id": plan, "status": "created"})
		case req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/subscriptions/") && strings.HasSuffix(req.URL.Path, "/cancel"):
			id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/subscriptions/"), "/cancel")
			if r.Gone[id] {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":"BAD_REQUEST_ERROR","description":"Subscription is not cancellable"}}`))
				return
			}
			r.Cancelled = append(r.Cancelled, id)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "cancelled"})
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/refund"):
			r.Refunds = append(r.Refunds, req.URL.Path)
			id := fmt.Sprintf("rfnd_%d", len(r.Refunds))
			pay := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/payments/"), "/refund")
			receipt, _ := body["receipt"].(string)
			if receipt == "" || len(receipt) > 40 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			r.receipts[pay] = append(r.receipts[pay], map[string]string{"id": id, "receipt": receipt})
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(r.server.Close)
	return r
}

// Orders is how many provider orders were created.
func (r *Razorpay) Orders() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.orders)
}

// Pay records a captured payment for a Razorpay order and returns the
// payment ID and the checkout signature the app would receive.
func (r *Razorpay) Pay(orderID string, amount int64) (string, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	id := fmt.Sprintf("pay_%d", r.seq)
	r.payments[id] = rzpPayment{ID: id, OrderID: orderID, Amount: amount, Currency: "INR", Status: "captured"}
	m := hmac.New(sha256.New, []byte("rzp_secret"))
	m.Write([]byte(orderID + "|" + id))
	return id, hex.EncodeToString(m.Sum(nil))
}

// Fail records a failed attempt on a Razorpay order (the buyer may try
// again in the same payment screen) and returns its payment ID.
func (r *Razorpay) Fail(orderID string, amount int64) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	id := fmt.Sprintf("pay_%d", r.seq)
	r.payments[id] = rzpPayment{ID: id, OrderID: orderID, Amount: amount, Currency: "INR", Status: "failed"}
	return id
}

// Cashfree

// Cashfree is a stand-in for the Cashfree PG API (version 2026-01-01):
// orders and subscriptions.
type Cashfree struct {
	server *httptest.Server
	mu     sync.Mutex
	// Orders are the orders created, by order ID, with their amount in
	// rupees and the customer phone.
	Orders map[string]map[string]any
	// Subscriptions are the mandates created, by subscription ID.
	Subscriptions map[string]map[string]any
	// Cancelled lists subscriptions cancelled.
	Cancelled []string
	payments  map[string][]map[string]any
	subPays   map[string][]map[string]any
	refunds   map[string]map[string]any
	// Down makes every call answer 503, as in a Cashfree outage.
	Down bool
	// Calls counts every call received, answered or not.
	Calls int
	// RefundsRefused makes Cashfree refuse every new refund (400), as it
	// does for a payment it cannot refund.
	RefundsRefused bool
	// PaymentChecks counts the times an order's payments were asked for.
	PaymentChecks int
	seq           int
}

func newCashfree(t testing.TB) *Cashfree {
	c := &Cashfree{Orders: map[string]map[string]any{}, Subscriptions: map[string]map[string]any{}, payments: map[string][]map[string]any{},
		subPays: map[string][]map[string]any{}, refunds: map[string]map[string]any{}}
	c.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.Calls++
		if c.Down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if req.Header.Get("x-client-id") != "cf_app" || req.Header.Get("x-client-secret") != "cf_secret" ||
			req.Header.Get("x-api-version") != "2026-01-01" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		d := json.NewDecoder(req.Body)
		d.UseNumber()
		_ = d.Decode(&body)
		parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/subscriptions":
			id, _ := body["subscription_id"].(string)
			cust, _ := body["customer_details"].(map[string]any)
			plan, _ := body["plan_details"].(map[string]any)
			auth, _ := body["authorization_details"].(map[string]any)
			methods, _ := auth["payment_methods"].([]any)
			if id == "" || cust["customer_phone"] == nil || cust["customer_email"] == nil || plan["plan_type"] != "PERIODIC" ||
				plan["plan_amount"] == nil || plan["plan_intervals"] == nil || auth["authorization_amount"] == nil ||
				len(methods) == 0 || slices.Contains(methods, any("enach")) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if _, dup := c.Subscriptions[id]; dup {
				w.WriteHeader(http.StatusConflict)
				return
			}
			c.Subscriptions[id] = body
			_ = json.NewEncoder(w).Encode(map[string]any{"subscription_id": id, "cf_subscription_id": 5000 + len(c.Subscriptions),
				"subscription_session_id": "sub_session_" + id, "subscription_status": "INITIALIZED"})
		case len(parts) >= 3 && parts[0] == "subscriptions":
			sub := parts[1]
			if _, ok := c.Subscriptions[sub]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			switch {
			case req.Method == http.MethodGet && len(parts) == 3 && parts[2] == "payments":
				items := c.subPays[sub]
				if items == nil {
					items = []map[string]any{}
				}
				_ = json.NewEncoder(w).Encode(items)
			case req.Method == http.MethodPost && len(parts) == 3 && parts[2] == "manage":
				if body["action"] != "CANCEL" || body["subscription_id"] != sub {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				c.Cancelled = append(c.Cancelled, sub)
				_ = json.NewEncoder(w).Encode(map[string]any{"subscription_id": sub, "subscription_status": "CANCELLED"})
			case req.Method == http.MethodGet && len(parts) == 4 && parts[2] == "refunds":
				r, ok := c.refunds[sub+"/"+parts[3]]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(r)
			case req.Method == http.MethodPost && len(parts) == 3 && parts[2] == "refunds":
				id, _ := body["refund_id"].(string)
				known := slices.ContainsFunc(c.subPays[sub], func(p map[string]any) bool { return p["payment_id"] == body["payment_id"] })
				if _, dup := c.refunds[sub+"/"+id]; dup || id == "" || len(id) > 40 || !known {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				c.seq++
				r := map[string]any{"cf_refund_id": 9000 + c.seq, "refund_id": id, "refund_amount": body["refund_amount"]}
				c.refunds[sub+"/"+id] = r
				_ = json.NewEncoder(w).Encode(r)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case req.Method == http.MethodPost && req.URL.Path == "/orders":
			id, _ := body["order_id"].(string)
			cust, _ := body["customer_details"].(map[string]any)
			if id == "" || cust["customer_phone"] == "" || cust["customer_phone"] == nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			c.Orders[id] = body
			_ = json.NewEncoder(w).Encode(map[string]any{"order_id": id, "cf_order_id": 1000 + len(c.Orders),
				"payment_session_id": "session_" + id, "order_status": "ACTIVE"})
		case req.Method == http.MethodGet && len(parts) == 3 && parts[0] == "orders" && parts[2] == "payments":
			c.PaymentChecks++
			items := c.payments[parts[1]]
			if items == nil {
				items = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(items)
		case req.Method == http.MethodGet && len(parts) == 4 && parts[2] == "refunds":
			r, ok := c.refunds[parts[1]+"/"+parts[3]]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(r)
		case req.Method == http.MethodPost && len(parts) == 3 && parts[2] == "refunds":
			if c.RefundsRefused {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			id, _ := body["refund_id"].(string)
			if _, dup := c.refunds[parts[1]+"/"+id]; dup || id == "" || len(id) > 40 {
				w.WriteHeader(http.StatusConflict)
				return
			}
			c.seq++
			r := map[string]any{"cf_refund_id": 9000 + c.seq, "refund_id": id, "refund_amount": body["refund_amount"]}
			c.refunds[parts[1]+"/"+id] = r
			_ = json.NewEncoder(w).Encode(r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(c.server.Close)
	return c
}

// Pay records a successful payment of the order's amount and returns its
// Cashfree payment ID.
func (c *Cashfree) Pay(orderID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	id := 880 + c.seq
	c.payments[orderID] = append(c.payments[orderID], map[string]any{"cf_payment_id": id, "order_id": orderID,
		"payment_amount": c.Orders[orderID]["order_amount"], "payment_currency": "INR", "payment_status": "SUCCESS"})
	return strconv.Itoa(id)
}

// Authorize records the buyer completing a subscription's mandate: the
// authorisation payment of its authorisation amount. It returns the Cashfree
// payment ID.
func (c *Cashfree) Authorize(sub string) string {
	return c.subPayment(sub, "AUTH", "SUCCESS")
}

// Charge records a periodic debit on a subscription (status SUCCESS or
// FAILED) at the plan amount and returns the Cashfree payment ID.
func (c *Cashfree) Charge(sub, status string) string {
	return c.subPayment(sub, "CHARGE", status)
}

func (c *Cashfree) subPayment(sub, kind, status string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	id := 770 + c.seq
	amount := c.Subscriptions[sub]["plan_details"].(map[string]any)["plan_amount"]
	if kind == "AUTH" {
		amount = c.Subscriptions[sub]["authorization_details"].(map[string]any)["authorization_amount"]
	}
	c.subPays[sub] = append(c.subPays[sub], map[string]any{"cf_payment_id": strconv.Itoa(id), "payment_id": fmt.Sprintf("pid-%s-%d", sub, id),
		"subscription_id": sub, "payment_type": kind, "payment_amount": amount, "payment_status": status})
	return strconv.Itoa(id)
}

// Fail records a failed attempt on a Cashfree order (the buyer may try
// again in the same payment screen) and returns its payment ID.
func (c *Cashfree) Fail(orderID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	id := 880 + c.seq
	c.payments[orderID] = append(c.payments[orderID], map[string]any{"cf_payment_id": id, "order_id": orderID,
		"payment_amount": c.Orders[orderID]["order_amount"], "payment_currency": "INR", "payment_status": "FAILED"})
	return strconv.Itoa(id)
}

// Refunds is how many refunds Cashfree made.
func (c *Cashfree) Refunds() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.refunds)
}

// CashfreeWebhook signs a webhook body as Cashfree does and returns the
// headers to send.
func CashfreeWebhook(body []byte, at time.Time) http.Header {
	ts := strconv.FormatInt(at.UnixMilli(), 10)
	m := hmac.New(sha256.New, []byte("cf_secret"))
	m.Write([]byte(ts))
	m.Write(body)
	return http.Header{"X-Webhook-Timestamp": {ts}, "X-Webhook-Signature": {base64.StdEncoding.EncodeToString(m.Sum(nil))},
		"Content-Type": {"application/json"}}
}

// WebhookSignature signs a webhook body.
func WebhookSignature(body []byte) string {
	m := hmac.New(sha256.New, []byte("whsec"))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// PNG is a drawn signature: a 240x90 PNG with a stroke.
func PNG() []byte {
	img := image.NewGray(image.Rect(0, 0, 240, 90))
	for x := range 240 {
		for y := range 90 {
			img.SetGray(x, y, color.Gray{Y: 255})
		}
		img.SetGray(x, 45+(x%20)-10, color.Gray{Y: 0})
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}
