// Package messaging sends email (Zoho ZeptoMail), WhatsApp one-time codes and
// notifications (Meta WhatsApp Cloud API templates), SMS codes and
// notifications (MSG91, India DLT templates) and push notifications (Firebase
// Cloud Messaging HTTP v1), behind small interfaces (section 23: OTPSender,
// Notifier). Bodies of failed calls are never logged: they may
// contain codes or numbers.
package messaging

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

// ErrNotConfigured means the provider has no credentials in this deployment.
var ErrNotConfigured = errors.New("messaging: provider not configured")

// ErrInvalidRecipient means the provider rejected the address or token for
// good (the caller should stop using it).
var ErrInvalidRecipient = errors.New("messaging: invalid recipient")

// Email is one message.
type Email struct {
	To          string
	ToName      string
	Subject     string
	HTML        string
	Text        string
	Attachments []Attachment
}

// Attachment is a file sent with a message (an invoice PDF).
type Attachment struct {
	Name string
	MIME string
	Data []byte
}

// Mailer sends email.
type Mailer interface {
	Send(ctx context.Context, m Email) error
}

// OTPSender sends a one-time code to a phone number (WhatsApp or SMS).
type OTPSender interface {
	SendCode(ctx context.Context, e164, code string) error
}

// TextSender sends a pre-approved template message (WhatsApp utility
// template or DLT SMS template) whose variables are filled in order.
type TextSender interface {
	SendTemplate(ctx context.Context, e164, template string, params []string) error
}

// DocumentSender sends a pre-approved template whose header is a document
// (a WhatsApp utility template with a PDF), with body variables in order.
type DocumentSender interface {
	SendDocument(ctx context.Context, e164, template string, params []string, doc Attachment) error
}

// Push is one notification. Phone numbers never go in a notification (AUTH-11).
type Push struct {
	// Token is the address the app registered for the device: the Firebase
	// Installation ID of that install of the app.
	Token string
	Title string
	Body  string
	Data  map[string]string
}

// Pusher delivers push notifications.
type Pusher interface {
	Send(ctx context.Context, p Push) error
}

var httpClient = &http.Client{Timeout: 10 * time.Second}

func postJSON(ctx context.Context, client *http.Client, u string, headers map[string]string, body any) (int, []byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	return res.StatusCode, out, nil
}

// ZeptoMail

// ZeptoMail sends transactional email through Zoho's email API (ZeptoMail,
// which its console now calls Zoho CPaaS), India data centre.
type ZeptoMail struct {
	Token    string
	From     string
	FromName string
	Endpoint string // default ZeptoMailEndpoint
	Client   *http.Client
}

// ZeptoMailEndpoint is the send address the console of an India account
// shows (Agents, SMTP/API, Host). BM_MAIL_API_URL replaces it.
const ZeptoMailEndpoint = "https://cpaas.zoho.in/v1.1/email"

// zeptoMailScheme is the authorization scheme of the ZeptoMail API.
const zeptoMailScheme = "Zoho-enczapikey"

func (z *ZeptoMail) Send(ctx context.Context, m Email) error {
	// The ZeptoMail console shows the token with its scheme in front
	// ("Zoho-enczapikey <token>") and copies both: either form is accepted.
	token := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(z.Token), zeptoMailScheme))
	if token == "" || z.From == "" {
		return ErrNotConfigured
	}
	endpoint := z.Endpoint
	if endpoint == "" {
		endpoint = ZeptoMailEndpoint
	}
	client := z.Client
	if client == nil {
		client = httpClient
	}
	body := map[string]any{
		"from":     map[string]string{"address": z.From, "name": z.FromName},
		"to":       []any{map[string]any{"email_address": map[string]string{"address": m.To, "name": m.ToName}}},
		"subject":  m.Subject,
		"htmlbody": m.HTML,
		"textbody": m.Text,
	}
	if len(m.Attachments) > 0 {
		files := make([]any, len(m.Attachments))
		for i, a := range m.Attachments {
			files[i] = map[string]string{"name": a.Name, "mime_type": a.MIME, "content": base64.StdEncoding.EncodeToString(a.Data)}
		}
		body["attachments"] = files
	}
	status, answer, err := postJSON(ctx, client, endpoint, map[string]string{"Authorization": zeptoMailScheme + " " + token}, body)
	if err != nil {
		return fmt.Errorf("zeptomail: %w", err)
	}
	if status >= 200 && status < 300 {
		return nil
	}
	codes, recipient := zeptoMailRefusal(answer)
	if recipient && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) {
		return ErrInvalidRecipient
	}
	if codes == "" {
		return fmt.Errorf("zeptomail: status %d", status)
	}
	return fmt.Errorf("zeptomail: status %d (%s)", status, codes)
}

// zeptoMailRefusal reads a refusal: its error codes with the field each one
// names, and whether the field is the recipient. Only a refusal of the
// recipient means the address is bad. The same status also answers a wrong
// token, a sender that is not allowed and a malformed request, and treating
// those as a bad address would mark every user's email unreachable. The
// messages and values of the answer are left out: they can quote the address.
func zeptoMailRefusal(answer []byte) (codes string, recipient bool) {
	var refusal struct {
		Error struct {
			Code    string `json:"code"`
			Details []struct {
				Code   string `json:"code"`
				Target string `json:"target"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(answer, &refusal) != nil {
		return "", false
	}
	parts := []string{}
	if code := providerCode(refusal.Error.Code); code != "" {
		parts = append(parts, code)
	}
	for _, d := range refusal.Error.Details {
		target := strings.ToLower(strings.TrimSpace(d.Target))
		if target == "to" || strings.HasPrefix(target, "to.") || strings.HasPrefix(target, "to[") {
			recipient = true
		}
		part := providerCode(d.Code)
		if field := providerCode(target); field != "" {
			part = strings.TrimSpace(part + " on " + field)
		}
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, ", "), recipient
}

// providerCode keeps a provider's short code or field name for an error
// message and drops anything else, so nothing personal reaches a log.
func providerCode(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 40 {
		return ""
	}
	for _, r := range v {
		ok := r == '_' || r == '.' || r == '[' || r == ']' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		if !ok {
			return ""
		}
	}
	return v
}

// WhatsApp

// WhatsApp sends authentication-template codes through the Meta Cloud API.
type WhatsApp struct {
	PhoneNumberID string
	Token         string
	Template      string
	Language      string
	BaseURL       string // default https://graph.facebook.com/v21.0
	Client        *http.Client
}

func (w *WhatsApp) SendCode(ctx context.Context, e164, code string) error {
	if w.PhoneNumberID == "" || w.Token == "" || w.Template == "" {
		return ErrNotConfigured
	}
	base := w.BaseURL
	if base == "" {
		base = "https://graph.facebook.com/v21.0"
	}
	client := w.Client
	if client == nil {
		client = httpClient
	}
	// Authentication templates carry the code in the body and in the
	// one-tap / copy-code button.
	body := map[string]any{
		"messaging_product": "whatsapp",
		"to":                e164,
		"type":              "template",
		"template": map[string]any{
			"name":     w.Template,
			"language": map[string]string{"code": w.Language},
			"components": []any{
				map[string]any{"type": "body", "parameters": []any{map[string]string{"type": "text", "text": code}}},
				map[string]any{"type": "button", "sub_type": "url", "index": "0",
					"parameters": []any{map[string]string{"type": "text", "text": code}}},
			},
		},
	}
	status, _, err := postJSON(ctx, client, base+"/"+url.PathEscape(w.PhoneNumberID)+"/messages",
		map[string]string{"Authorization": "Bearer " + w.Token}, body)
	if err != nil {
		return fmt.Errorf("whatsapp: %w", err)
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusBadRequest:
		return ErrInvalidRecipient
	default:
		return fmt.Errorf("whatsapp: status %d", status)
	}
}

// SendTemplate sends a pre-approved utility template (NOTIF-04); params fill
// the body variables {{1}}, {{2}}, ... in order.
func (w *WhatsApp) SendTemplate(ctx context.Context, e164, template string, params []string) error {
	if w.PhoneNumberID == "" || w.Token == "" || template == "" {
		return ErrNotConfigured
	}
	return w.sendTemplate(ctx, e164, template, []any{map[string]any{"type": "body", "parameters": textParams(params)}})
}

// SendDocument uploads the document to WhatsApp's media store (kept there by
// Meta for 30 days, never behind a public link) and sends a utility template
// whose header shows it.
func (w *WhatsApp) SendDocument(ctx context.Context, e164, template string, params []string, doc Attachment) error {
	if w.PhoneNumberID == "" || w.Token == "" || template == "" {
		return ErrNotConfigured
	}
	id, err := w.upload(ctx, doc)
	if err != nil {
		return err
	}
	header := map[string]any{"type": "header", "parameters": []any{map[string]any{
		"type": "document", "document": map[string]string{"id": id, "filename": doc.Name}}}}
	return w.sendTemplate(ctx, e164, template, []any{header, map[string]any{"type": "body", "parameters": textParams(params)}})
}

func (w *WhatsApp) base() (string, *http.Client) {
	base := w.BaseURL
	if base == "" {
		base = "https://graph.facebook.com/v21.0"
	}
	client := w.Client
	if client == nil {
		client = httpClient
	}
	return base, client
}

func textParams(params []string) []any {
	values := make([]any, len(params))
	for i, p := range params {
		values[i] = map[string]string{"type": "text", "text": p}
	}
	return values
}

func (w *WhatsApp) upload(ctx context.Context, doc Attachment) (string, error) {
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	_ = form.WriteField("messaging_product", "whatsapp")
	_ = form.WriteField("type", doc.MIME)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, doc.Name))
	h.Set("Content-Type", doc.MIME)
	part, err := form.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(doc.Data); err != nil {
		return "", err
	}
	if err := form.Close(); err != nil {
		return "", err
	}
	base, client := w.base()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/"+url.PathEscape(w.PhoneNumberID)+"/media", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+w.Token)
	res, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("whatsapp: %w", err)
	}
	defer res.Body.Close()
	var out struct {
		ID string `json:"id"`
	}
	data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode >= 300 || json.Unmarshal(data, &out) != nil || out.ID == "" {
		return "", fmt.Errorf("whatsapp: media upload status %d", res.StatusCode)
	}
	return out.ID, nil
}

func (w *WhatsApp) sendTemplate(ctx context.Context, e164, template string, components []any) error {
	base, client := w.base()
	body := map[string]any{
		"messaging_product": "whatsapp",
		"to":                e164,
		"type":              "template",
		"template": map[string]any{
			"name":       template,
			"language":   map[string]string{"code": w.Language},
			"components": components,
		},
	}
	status, _, err := postJSON(ctx, client, base+"/"+url.PathEscape(w.PhoneNumberID)+"/messages",
		map[string]string{"Authorization": "Bearer " + w.Token}, body)
	if err != nil {
		return fmt.Errorf("whatsapp: %w", err)
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusBadRequest:
		return ErrInvalidRecipient
	default:
		return fmt.Errorf("whatsapp: status %d", status)
	}
}

// MSG91

// MSG91 sends SMS through MSG91's Flow API with India DLT templates
// (AUTH-04, NOTIF-04). Templates and sender ID are registered on the DLT
// platform first; each template's variables are named VAR1, VAR2, ... except
// the one-time-code template, whose variable name is OTPVar.
type MSG91 struct {
	AuthKey       string
	OTPTemplateID string
	OTPVar        string // default "otp"
	BaseURL       string // default https://control.msg91.com/api/v5
	Client        *http.Client
}

// SendCode sends a one-time code with the OTP template.
func (m *MSG91) SendCode(ctx context.Context, e164, code string) error {
	if m.OTPTemplateID == "" {
		return ErrNotConfigured
	}
	name := m.OTPVar
	if name == "" {
		name = "otp"
	}
	return m.flow(ctx, e164, m.OTPTemplateID, map[string]string{name: code})
}

// SendTemplate sends a DLT template; params fill VAR1, VAR2, ... in order.
func (m *MSG91) SendTemplate(ctx context.Context, e164, template string, params []string) error {
	vars := make(map[string]string, len(params))
	for i, p := range params {
		vars[fmt.Sprintf("VAR%d", i+1)] = p
	}
	return m.flow(ctx, e164, template, vars)
}

func (m *MSG91) flow(ctx context.Context, e164, templateID string, vars map[string]string) error {
	if m.AuthKey == "" || templateID == "" {
		return ErrNotConfigured
	}
	base := m.BaseURL
	if base == "" {
		base = "https://control.msg91.com/api/v5"
	}
	client := m.Client
	if client == nil {
		client = httpClient
	}
	recipient := map[string]string{"mobiles": e164}
	for k, v := range vars {
		recipient[k] = v
	}
	body := map[string]any{"template_id": templateID, "short_url": "0", "recipients": []any{recipient}}
	status, out, err := postJSON(ctx, client, base+"/flow", map[string]string{"authkey": m.AuthKey}, body)
	if err != nil {
		return fmt.Errorf("msg91: %w", err)
	}
	var res struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(out, &res)
	switch {
	case status >= 200 && status < 300 && res.Type == "success":
		return nil
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("msg91: authkey refused (status %d)", status)
	case status == http.StatusBadRequest || status >= 200 && status < 300 && res.Type == "error":
		// MSG91 answers 200 with type "error" for a bad number.
		return ErrInvalidRecipient
	default:
		return fmt.Errorf("msg91: status %d", status)
	}
}

// FCM

// FCM sends push notifications through Firebase Cloud Messaging HTTP v1. A
// device is addressed by its Firebase Installation ID (the "fid" field),
// which replaced registration tokens.
type FCM struct {
	ProjectID string
	Tokens    oauth2.TokenSource
	Client    *http.Client
}

func (f *FCM) Send(ctx context.Context, p Push) error {
	if f.ProjectID == "" || f.Tokens == nil {
		return ErrNotConfigured
	}
	tok, err := f.Tokens.Token()
	if err != nil {
		return fmt.Errorf("fcm: auth: %w", err)
	}
	client := f.Client
	if client == nil {
		client = httpClient
	}
	msg := map[string]any{
		"message": map[string]any{
			"fid":          p.Token,
			"notification": map[string]string{"title": p.Title, "body": p.Body},
			"data":         p.Data,
			"android":      map[string]any{"priority": "HIGH"},
		},
	}
	status, body, err := postJSON(ctx, client,
		"https://fcm.googleapis.com/v1/projects/"+url.PathEscape(f.ProjectID)+"/messages:send",
		map[string]string{"Authorization": "Bearer " + tok.AccessToken}, msg)
	if err != nil {
		return fmt.Errorf("fcm: %w", err)
	}
	if status >= 200 && status < 300 {
		return nil
	}
	if status == http.StatusNotFound || bytes.Contains(body, []byte("UNREGISTERED")) || bytes.Contains(body, []byte("INVALID_ARGUMENT")) {
		return ErrInvalidRecipient
	}
	return fmt.Errorf("fcm: status %d", status)
}

// Turnstile

// Turnstile verifies Cloudflare Turnstile tokens from web forms (AUTH-06).
type Turnstile struct {
	Secret string
	Client *http.Client
}

// Verify reports whether the token is valid for the client IP.
func (t *Turnstile) Verify(ctx context.Context, token, ip string) error {
	if t.Secret == "" {
		return ErrNotConfigured
	}
	if token == "" {
		return errors.New("turnstile: missing token")
	}
	client := t.Client
	if client == nil {
		client = httpClient
	}
	form := url.Values{"secret": {t.Secret}, "response": {token}, "remoteip": {ip}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://challenges.cloudflare.com/turnstile/v0/siteverify", bytes.NewBufferString(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("turnstile: %w", err)
	}
	defer res.Body.Close()
	var out struct {
		Success bool `json:"success"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&out); err != nil || !out.Success {
		return errors.New("turnstile: not verified")
	}
	return nil
}
