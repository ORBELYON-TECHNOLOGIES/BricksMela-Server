package messaging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"bricksmela/backend/internal/platform/breaker"
)

// fake answers every request with a fixed status and body and keeps the
// last request, standing in for a provider's API.
type fake struct {
	status int
	body   string
	err    error
	req    *http.Request
	sent   []byte
	calls  int
}

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.req = r
	f.calls++
	if r.Body != nil {
		f.sent, _ = io.ReadAll(r.Body)
	}
	if f.err != nil {
		return nil, f.err
	}
	return &http.Response{StatusCode: f.status, Body: io.NopCloser(strings.NewReader(f.body)), Header: http.Header{}}, nil
}

func (f *fake) client() *http.Client { return &http.Client{Transport: f} }

func (f *fake) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(f.sent, &m); err != nil {
		t.Fatalf("request body: %v", err)
	}
	return m
}

var errOffline = errors.New("connection refused")

func TestZeptoMail(t *testing.T) {
	ctx := context.Background()
	if err := (&ZeptoMail{}).Send(ctx, Email{To: "a@b.com"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unconfigured: %v", err)
	}
	f := &fake{status: 201}
	z := &ZeptoMail{Token: "tok", From: "no-reply@bricksmela.com", FromName: "BricksMela", Client: f.client()}
	if err := z.Send(ctx, Email{To: "tina@example.com", ToName: "Tina", Subject: "Hi", HTML: "<p>x</p>", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if f.req.URL.String() != "https://cpaas.zoho.in/v1.1/email" || f.req.Header.Get("Authorization") != "Zoho-enczapikey tok" {
		t.Fatalf("request: %s %v", f.req.URL, f.req.Header)
	}
	if !bytes.Contains(f.sent, []byte(`"address":"tina@example.com"`)) || f.json(t)["subject"] != "Hi" {
		t.Fatalf("body: %s", f.sent)
	}
	// The token as the console copies it, scheme included, sends the same header.
	for _, stored := range []string{"Zoho-enczapikey tok", " Zoho-enczapikey  tok\n"} {
		z.Token = stored
		if err := z.Send(ctx, Email{To: "tina@example.com"}); err != nil {
			t.Fatal(err)
		}
		if got := f.req.Header.Get("Authorization"); got != "Zoho-enczapikey tok" {
			t.Fatalf("token stored as %q sent %q", stored, got)
		}
	}
	z.Token = "Zoho-enczapikey"
	if err := z.Send(ctx, Email{To: "a@b.com"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("scheme without a token: %v", err)
	}
	z.Token = "tok"
	// Only a refusal that names the recipient means a bad address.
	f.body = `{"error":{"code":"TM_4001","details":[{"code":"SM_113","message":"Mandatory Field \"to\" has Invalid Value.","target":"to","target_value":"x"}],"message":"Invalid email"}}`
	for _, status := range []int{400, 422} {
		f.status = status
		if err := z.Send(ctx, Email{To: "x"}); !errors.Is(err, ErrInvalidRecipient) {
			t.Errorf("status %d, recipient refused: %v", status, err)
		}
	}
	// A wrong token, a sender that is not allowed and an answer that cannot
	// be read are faults of the setup: the address is not blamed, and the
	// error names the codes without quoting the answer's text.
	for _, body := range []string{
		`{"error":{"code":"TM_4001","details":[{"code":"SM_133","message":"Not a valid Sender Domain tina@example.com","target":"from"}],"message":"Access Denied"}}`,
		`{"error":{"code":"SERR_157","message":"API key is invalid."}}`,
		`<html>Bad Request</html>`,
		``,
	} {
		f.status, f.body = 400, body
		err := z.Send(ctx, Email{To: "tina@example.com"})
		if err == nil || errors.Is(err, ErrInvalidRecipient) {
			t.Fatalf("answer %q: %v", body, err)
		}
		if strings.Contains(err.Error(), "tina") || strings.Contains(err.Error(), "invalid.") {
			t.Fatalf("answer %q: the error quotes the answer: %v", body, err)
		}
	}
	f.body = `{"error":{"code":"TM_4001","details":[{"code":"SM_133","target":"from"}]}}`
	if err := z.Send(ctx, Email{To: "x"}); err == nil || !strings.Contains(err.Error(), "status 400 (TM_4001, SM_133 on from)") {
		t.Fatalf("codes in the error: %v", err)
	}
	f.body = ""
	f.status = 500
	if err := z.Send(ctx, Email{To: "x"}); err == nil || errors.Is(err, ErrInvalidRecipient) {
		t.Fatalf("server error: %v", err)
	}
	f.err = errOffline
	if err := z.Send(ctx, Email{To: "x"}); err == nil {
		t.Fatal("network failure hidden")
	}
}

func TestWhatsApp(t *testing.T) {
	ctx := context.Background()
	if err := (&WhatsApp{}).SendCode(ctx, "+919830012345", "123456"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unconfigured code: %v", err)
	}
	if err := (&WhatsApp{PhoneNumberID: "p", Token: "t"}).SendTemplate(ctx, "+91", "", nil); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("template without a name: %v", err)
	}
	f := &fake{status: 200, body: `{"messages":[{"id":"wamid"}]}`}
	w := &WhatsApp{PhoneNumberID: "1055", Token: "tok", Template: "bm_otp", Language: "en", Client: f.client()}
	if err := w.SendCode(ctx, "919830012345", "482910"); err != nil {
		t.Fatal(err)
	}
	if f.req.URL.String() != "https://graph.facebook.com/v21.0/1055/messages" || f.req.Header.Get("Authorization") != "Bearer tok" {
		t.Fatalf("request: %s", f.req.URL)
	}
	// The code fills the body and the copy-code button.
	if n := bytes.Count(f.sent, []byte(`"text":"482910"`)); n != 2 {
		t.Fatalf("code appears %d times: %s", n, f.sent)
	}
	if err := w.SendTemplate(ctx, "919830012345", "bm_new_lead", []string{"Tina P.", "Lake View"}); err != nil {
		t.Fatal(err)
	}
	tpl := f.json(t)["template"].(map[string]any)
	params := tpl["components"].([]any)[0].(map[string]any)["parameters"].([]any)
	if tpl["name"] != "bm_new_lead" || len(params) != 2 || params[1].(map[string]any)["text"] != "Lake View" {
		t.Fatalf("template body: %s", f.sent)
	}
	for _, send := range []func() error{
		func() error { return w.SendCode(ctx, "x", "1") },
		func() error { return w.SendTemplate(ctx, "x", "t", nil) },
	} {
		f.status = 400
		if err := send(); !errors.Is(err, ErrInvalidRecipient) {
			t.Errorf("bad number: %v", err)
		}
		f.status = 503
		if err := send(); err == nil || errors.Is(err, ErrInvalidRecipient) {
			t.Errorf("outage: %v", err)
		}
		f.err = errOffline
		if err := send(); err == nil {
			t.Error("network failure hidden")
		}
		f.err = nil
	}
}

func TestMSG91Requests(t *testing.T) {
	ctx := context.Background()
	if err := (&MSG91{AuthKey: "k"}).SendCode(ctx, "91", "1"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("no OTP template: %v", err)
	}
	if err := (&MSG91{}).SendTemplate(ctx, "91", "tpl", nil); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("no auth key: %v", err)
	}
	f := &fake{status: 200, body: `{"type":"success"}`}
	m := &MSG91{AuthKey: "key", OTPTemplateID: "otp-tpl", Client: f.client()}
	if err := m.SendCode(ctx, "919830012345", "112233"); err != nil {
		t.Fatal(err)
	}
	r := f.json(t)["recipients"].([]any)[0].(map[string]any)
	if f.req.URL.String() != "https://control.msg91.com/api/v5/flow" || f.req.Header.Get("authkey") != "key" ||
		r["otp"] != "112233" || r["mobiles"] != "919830012345" {
		t.Fatalf("OTP request: %s %s", f.req.URL, f.sent)
	}
	m.OTPVar = "code"
	_ = m.SendCode(ctx, "919830012345", "445566")
	if r := f.json(t)["recipients"].([]any)[0].(map[string]any); r["code"] != "445566" {
		t.Fatalf("custom OTP variable: %s", f.sent)
	}
	if err := m.SendTemplate(ctx, "919830012345", "lead-tpl", []string{"Tina P.", "Lake View"}); err != nil {
		t.Fatal(err)
	}
	if r := f.json(t)["recipients"].([]any)[0].(map[string]any); r["VAR1"] != "Tina P." || r["VAR2"] != "Lake View" || f.json(t)["template_id"] != "lead-tpl" {
		t.Fatalf("template request: %s", f.sent)
	}
	f.err = errOffline
	if err := m.SendCode(ctx, "91", "1"); err == nil {
		t.Fatal("network failure hidden")
	}
}

type tokens struct{ err error }

func (s tokens) Token() (*oauth2.Token, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &oauth2.Token{AccessToken: "fcm-token"}, nil
}

func TestFCM(t *testing.T) {
	ctx := context.Background()
	if err := (&FCM{}).Send(ctx, Push{Token: "d"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unconfigured: %v", err)
	}
	if err := (&FCM{ProjectID: "bm", Tokens: tokens{err: errOffline}}).Send(ctx, Push{Token: "d"}); err == nil {
		t.Fatal("auth failure hidden")
	}
	f := &fake{status: 200, body: `{"name":"projects/bm/messages/1"}`}
	c := &FCM{ProjectID: "bm-prod", Tokens: tokens{}, Client: f.client()}
	if err := c.Send(ctx, Push{Token: "device-1", Title: "New lead", Body: "Tina P. tagged Lake View", Data: map[string]string{"listingId": "L1"}}); err != nil {
		t.Fatal(err)
	}
	msg := f.json(t)["message"].(map[string]any)
	if f.req.URL.String() != "https://fcm.googleapis.com/v1/projects/bm-prod/messages:send" || f.req.Header.Get("Authorization") != "Bearer fcm-token" ||
		msg["fid"] != "device-1" || msg["token"] != nil || msg["data"].(map[string]any)["listingId"] != "L1" {
		t.Fatalf("push request: %s %s", f.req.URL, f.sent)
	}
	for _, gone := range []fake{{status: 404}, {status: 400, body: `{"error":{"status":"INVALID_ARGUMENT"}}`}, {status: 403, body: `"UNREGISTERED"`}} {
		f.status, f.body = gone.status, gone.body
		if err := c.Send(ctx, Push{Token: "old"}); !errors.Is(err, ErrInvalidRecipient) {
			t.Errorf("status %d %s: %v", gone.status, gone.body, err)
		}
	}
	f.status, f.body = 500, "{}"
	if err := c.Send(ctx, Push{Token: "d"}); err == nil || errors.Is(err, ErrInvalidRecipient) {
		t.Fatalf("server error: %v", err)
	}
	f.err = errOffline
	if err := c.Send(ctx, Push{Token: "d"}); err == nil {
		t.Fatal("network failure hidden")
	}
}

func TestTurnstile(t *testing.T) {
	ctx := context.Background()
	if err := (&Turnstile{}).Verify(ctx, "tok", "1.2.3.4"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unconfigured: %v", err)
	}
	f := &fake{status: 200, body: `{"success":true}`}
	ts := &Turnstile{Secret: "s3cret", Client: f.client()}
	if err := ts.Verify(ctx, "", "1.2.3.4"); err == nil {
		t.Fatal("missing token accepted")
	}
	if err := ts.Verify(ctx, "tok", "1.2.3.4"); err != nil {
		t.Fatal(err)
	}
	form, _ := url.ParseQuery(string(f.sent))
	if f.req.URL.Host != "challenges.cloudflare.com" || form.Get("secret") != "s3cret" || form.Get("response") != "tok" || form.Get("remoteip") != "1.2.3.4" {
		t.Fatalf("siteverify request: %s %s", f.req.URL, f.sent)
	}
	for _, body := range []string{`{"success":false}`, `not json`, ``} {
		f.body = body
		if err := ts.Verify(ctx, "tok", ""); err == nil {
			t.Errorf("answer %q accepted", body)
		}
	}
	f.err = errOffline
	if err := ts.Verify(ctx, "tok", ""); err == nil {
		t.Fatal("network failure accepted")
	}
}

// The mail service behind a circuit breaker, as the app builds it: after the
// failures in a row the breaker allows, sending fails at once with
// breaker.ErrOpen and the service is not called; a bad address (400) is the
// service working and never opens it; after the open time one trial goes
// through and a success closes the breaker.
func TestMailBehindABreaker(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	f := &fake{status: 400, body: `{"error":{"code":"TM_4001","details":[{"code":"SM_113","target":"to"}]}}`}
	b := breaker.New("zeptomail", 3, 30*time.Second, func() time.Time { return now })
	z := &ZeptoMail{Token: "tok", From: "no-reply@bricksmela.com", Client: b.Client(5*time.Second, f)}
	mail := Email{To: "tina@example.com", Subject: "Hi", Text: "x"}
	for range 10 {
		if err := z.Send(ctx, mail); !errors.Is(err, ErrInvalidRecipient) {
			t.Fatalf("bad address: %v", err)
		}
	}
	if b.Open() {
		t.Fatal("refused addresses opened the breaker")
	}
	f.status = 503
	for range 2 {
		_ = z.Send(ctx, mail)
	}
	f.status, f.err = 0, errOffline
	if err := z.Send(ctx, mail); err == nil || errors.Is(err, breaker.ErrOpen) {
		t.Fatalf("third failure: %v", err)
	}
	calls := f.calls
	for range 5 {
		if err := z.Send(ctx, mail); !errors.Is(err, breaker.ErrOpen) {
			t.Fatalf("while open: %v, want breaker.ErrOpen", err)
		}
	}
	if f.calls != calls {
		t.Fatalf("the mail service was called %d times while the breaker was open", f.calls-calls)
	}
	f.status, f.err = 201, nil
	now = now.Add(31 * time.Second)
	if err := z.Send(ctx, mail); err != nil || b.Open() {
		t.Fatalf("after recovery: %v, open %v", err, b.Open())
	}
}
