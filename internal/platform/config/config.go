// Package config reads every setting from environment variables (section 23:
// no addresses, sizes or secrets in code). Secrets arrive through the
// encrypted secret files mounted by Docker Compose (SEC-05), never the repo.
package config

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"bricksmela/backend"
)

// Env names the deployment. Production refuses to start with anything unsafe.
type Env string

const (
	Development Env = "development"
	Test        Env = "test"
	Production  Env = "production"
)

// Config is every setting of the API and the worker, read once at start.
type Config struct {
	Env      Env
	HTTPAddr string // API listen address, e.g. ":8080"
	// PprofAddr serves Go profiles on an internal port only; empty disables.
	PprofAddr string

	DatabaseURL string
	DBMaxConns  int32
	// MaxInFlight caps requests in progress per API instance (load
	// shedding); 0 means 64 per CPU.
	MaxInFlight int
	// ShutdownDrain is how long the API keeps serving after it is told to
	// stop, with /readyz already answering "not ready"; 0 stops at once.
	ShutdownDrain  time.Duration
	RedisURL       string
	PublicBaseURL  string // https://api.bricksmela.com
	WebsiteBaseURL string // https://bricksmela.com (share links, legal pages)

	// Token signing: Ed25519 seed (32 bytes, hex). Rotating it signs everyone out.
	TokenSeed       []byte
	AccessTokenTTL  time.Duration
	RefreshTokenTTL time.Duration
	StaffSessionTTL time.Duration

	// Field encryption for phone numbers and TOTP secrets (AES-256-GCM, SEC-08)
	// and the keyed hash used to look them up without decrypting.
	FieldKey []byte
	IndexKey []byte

	// Trusted proxy: the API sits behind Nginx and Cloudflare (section 21.1),
	// so the client address is read from CF-Connecting-IP only when set.
	TrustCloudflare bool

	// CORSOrigins may call the API from a browser: the website and the admin
	// web panel, for example https://bricksmela.com.
	CORSOrigins []string

	// Firebase App Check (sensitive endpoints, AUTH-10). Empty project disables
	// the check outside production only.
	AppCheckProjectNumber string

	GoogleClientIDs []string // accepted ID token audiences (web client ID)

	ZeptoMailToken string
	// MailAPIURL is the provider's send address; empty means the one in
	// the messaging package (the India host the console shows).
	MailAPIURL   string
	MailFrom     string
	MailFromName string

	WhatsAppPhoneNumberID string
	WhatsAppToken         string
	WhatsAppTemplate      string
	WhatsAppLanguage      string

	// MSG91 SMS (code ready, AUTH-04 / NOTIF-04): used only when the SMS
	// switches are on; DLT sender and templates registered first.
	MSG91AuthKey       string
	MSG91OTPTemplateID string
	MSG91OTPVar        string

	// Setu DigiLocker e-KYC (code ready, MOD-05): sandbox
	// https://dg-sandbox.setu.co, production https://dg.setu.co.
	SetuBaseURL           string
	SetuClientID          string
	SetuClientSecret      string
	SetuProductInstanceID string

	// OTLPEndpoint receives traces (Jaeger v2, http://jaeger:4318); empty
	// turns tracing off. Version names the build in traces.
	OTLPEndpoint string
	Version      string

	// SafetyURL is the internal photo safety service (MEDIA-07).
	SafetyURL string

	// PasswordDenylistFile is the offline list of 100,000 common or
	// breached passwords (AUTH-02), required in production.
	PasswordDenylistFile string

	// SupportEmailSecret signs emails the Cloudflare Email Worker forwards
	// to support (SUP-02).
	SupportEmailSecret string

	R2AccountID     string
	R2AccessKey     string
	R2SecretKey     string
	R2PublicBucket  string // processed photos behind the CDN (signed GET)
	R2PrivateBucket string // signatures, ID documents, exports, invoices
	R2UploadBucket  string // raw uploads awaiting checks
	R2Endpoint      string // override for tests; default from account ID
	// CDNBaseURL serves the public bucket: free-preview cover photos only.
	CDNBaseURL  string
	PhotoURLTTL time.Duration

	TurnstileSecret string

	// ProvidersLater names the outside services that are deliberately not
	// connected yet (BM_PROVIDERS_LATER: "whatsapp", "payments"). Production
	// starts without their keys, and what depends on them answers that it
	// is not available. A service that is not named here must be complete.
	ProvidersLater []string

	// PaymentGateway takes every new online payment: "cashfree" (now) or
	// "razorpay" (after the move to the company). There is no fallback. The
	// other gateway's keys are needed only while it still serves payments,
	// subscriptions or refunds it already holds.
	PaymentGateway string

	RazorpayKeyID         string
	RazorpayKeySecret     string
	RazorpayWebhookSecret string

	// Cashfree: the secret key also signs its webhooks. Base URL is the
	// production API unless set (https://sandbox.cashfree.com/pg for tests).
	CashfreeAppID     string
	CashfreeSecretKey string
	CashfreeBaseURL   string

	PlayPackageName string
	// Google Play real-time notifications arrive by Pub/Sub push with an
	// OIDC token for this audience from this service account.
	PlayRTDNAudience       string
	PlayRTDNServiceAccount string
	GoogleServiceAccount   []byte // JSON, for Play Developer API and FCM
	FCMProjectID           string
}

// buildVersion is the version of the source tree this binary was built
// from: the VERSION file at the top of the repository, compiled in.
var buildVersion = backend.Version()

// BuildVersion is the version this binary was built as. Config.Version is
// what the deployment says is running (BM_VERSION); the two differ when an
// image was tagged or started with the wrong version.
func BuildVersion() string { return buildVersion }

// Load reads and validates the configuration.
func Load() (*Config, error) {
	var errs []error
	sec := func(name string) string {
		v, err := secret(name)
		if err != nil {
			errs = append(errs, err)
		}
		return v
	}
	c := &Config{
		Env:            Env(get("BM_ENV", string(Development))),
		HTTPAddr:       get("BM_HTTP_ADDR", ":8080"),
		PprofAddr:      get("BM_PPROF_ADDR", ""),
		DatabaseURL:    sec("BM_DATABASE_URL"),
		RedisURL:       sec("BM_REDIS_URL"),
		PublicBaseURL:  strings.TrimRight(get("BM_PUBLIC_BASE_URL", ""), "/"),
		WebsiteBaseURL: strings.TrimRight(get("BM_WEBSITE_BASE_URL", ""), "/"),

		AccessTokenTTL:  duration("BM_ACCESS_TOKEN_TTL", 15*time.Minute),
		RefreshTokenTTL: duration("BM_REFRESH_TOKEN_TTL", 30*24*time.Hour),
		StaffSessionTTL: duration("BM_STAFF_SESSION_TTL", 8*time.Hour),
		PhotoURLTTL:     duration("BM_PHOTO_URL_TTL", 10*time.Minute),

		TrustCloudflare:       get("BM_TRUST_CLOUDFLARE", "true") == "true",
		CORSOrigins:           list("BM_CORS_ORIGINS"),
		AppCheckProjectNumber: get("BM_APPCHECK_PROJECT_NUMBER", ""),
		GoogleClientIDs:       list("BM_GOOGLE_CLIENT_IDS"),

		ZeptoMailToken: sec("BM_ZEPTOMAIL_TOKEN"),
		MailAPIURL:     get("BM_MAIL_API_URL", ""),
		MailFrom:       get("BM_MAIL_FROM", ""),
		MailFromName:   get("BM_MAIL_FROM_NAME", "BricksMela"),

		WhatsAppPhoneNumberID: get("BM_WHATSAPP_PHONE_NUMBER_ID", ""),
		WhatsAppToken:         sec("BM_WHATSAPP_TOKEN"),
		WhatsAppTemplate:      get("BM_WHATSAPP_TEMPLATE", ""),
		WhatsAppLanguage:      get("BM_WHATSAPP_LANGUAGE", "en"),
		MSG91AuthKey:          sec("BM_MSG91_AUTHKEY"),
		MSG91OTPTemplateID:    get("BM_MSG91_OTP_TEMPLATE_ID", ""),
		MSG91OTPVar:           get("BM_MSG91_OTP_VAR", "otp"),
		SetuBaseURL:           get("BM_SETU_BASE_URL", "https://dg-sandbox.setu.co"),
		SetuClientID:          get("BM_SETU_CLIENT_ID", ""),
		SetuClientSecret:      sec("BM_SETU_CLIENT_SECRET"),
		SetuProductInstanceID: get("BM_SETU_PRODUCT_INSTANCE_ID", ""),
		SafetyURL:             strings.TrimRight(get("BM_SAFETY_URL", ""), "/"),
		OTLPEndpoint:          strings.TrimRight(get("BM_OTLP_ENDPOINT", ""), "/"),
		Version:               get("BM_VERSION", buildVersion),
		SupportEmailSecret:    sec("BM_SUPPORT_EMAIL_SECRET"),
		PasswordDenylistFile:  get("BM_PASSWORD_DENYLIST_FILE", ""),

		R2AccountID:     get("BM_R2_ACCOUNT_ID", ""),
		R2AccessKey:     sec("BM_R2_ACCESS_KEY"),
		R2SecretKey:     sec("BM_R2_SECRET_KEY"),
		R2PublicBucket:  get("BM_R2_PUBLIC_BUCKET", ""),
		R2PrivateBucket: get("BM_R2_PRIVATE_BUCKET", ""),
		R2UploadBucket:  get("BM_R2_UPLOAD_BUCKET", ""),
		R2Endpoint:      get("BM_R2_ENDPOINT", ""),
		CDNBaseURL:      strings.TrimRight(get("BM_CDN_BASE_URL", ""), "/"),
		TurnstileSecret: sec("BM_TURNSTILE_SECRET"),

		ProvidersLater:        list("BM_PROVIDERS_LATER"),
		PaymentGateway:        get("BM_PAYMENT_GATEWAY", "cashfree"),
		RazorpayKeyID:         get("BM_RAZORPAY_KEY_ID", ""),
		RazorpayKeySecret:     sec("BM_RAZORPAY_KEY_SECRET"),
		RazorpayWebhookSecret: sec("BM_RAZORPAY_WEBHOOK_SECRET"),
		CashfreeAppID:         get("BM_CASHFREE_APP_ID", ""),
		CashfreeSecretKey:     sec("BM_CASHFREE_SECRET_KEY"),
		CashfreeBaseURL:       get("BM_CASHFREE_BASE_URL", ""),

		PlayPackageName:        get("BM_PLAY_PACKAGE_NAME", "com.bricksmela.app"),
		PlayRTDNAudience:       get("BM_PLAY_RTDN_AUDIENCE", ""),
		PlayRTDNServiceAccount: get("BM_PLAY_RTDN_SERVICE_ACCOUNT", ""),
		GoogleServiceAccount:   []byte(sec("BM_GOOGLE_SERVICE_ACCOUNT_JSON")),
		FCMProjectID:           get("BM_FCM_PROJECT_ID", ""),
	}
	conns, err := strconv.ParseInt(get("BM_DB_MAX_CONNS", "0"), 10, 32)
	if err != nil || conns < 0 || conns > 10000 {
		return nil, errors.New("BM_DB_MAX_CONNS must be a whole number from 0 to 10000")
	}
	c.DBMaxConns = int32(conns)
	inflight, err := strconv.Atoi(get("BM_MAX_INFLIGHT", "0"))
	if err != nil || inflight < 0 || inflight > 100000 {
		return nil, errors.New("BM_MAX_INFLIGHT must be a whole number from 0 to 100000")
	}
	c.MaxInFlight = inflight
	c.ShutdownDrain = min(duration("BM_SHUTDOWN_DRAIN", 0), 15*time.Second)

	if c.TokenSeed, err = hexKey("BM_TOKEN_SEED", 32); err != nil {
		errs = append(errs, err)
	}
	if c.FieldKey, err = b64Key("BM_FIELD_KEY", 32); err != nil {
		errs = append(errs, err)
	}
	if c.IndexKey, err = b64Key("BM_INDEX_KEY", 32); err != nil {
		errs = append(errs, err)
	}
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("BM_DATABASE_URL is required"))
	}
	if c.RedisURL == "" {
		errs = append(errs, errors.New("BM_REDIS_URL is required"))
	}
	switch c.Env {
	case Development, Test, Production:
	default:
		errs = append(errs, fmt.Errorf("BM_ENV %q is not development, test or production", c.Env))
	}
	if c.Env == Production {
		errs = append(errs, c.productionChecks()...)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

// DatabaseURL reads the database URL and nothing else, for the commands that
// touch only the schema and its reference data (migrate up, down-to and
// import-pincodes). They can then prepare the database before the provider
// accounts exist, where Load refuses an incomplete production configuration.
func DatabaseURL() (string, error) {
	url, err := secret("BM_DATABASE_URL")
	if err != nil {
		return "", err
	}
	if url == "" {
		return "", errors.New("BM_DATABASE_URL is required")
	}
	return url, nil
}

// MailSettings is what sending an email needs.
type MailSettings struct {
	Token    string
	From     string
	FromName string
	APIURL   string
}

// Mail reads the email settings and nothing else, so the sender can be
// tried ("bm mail test") before the other providers' accounts exist, where
// Load refuses an incomplete production configuration.
func Mail() (MailSettings, error) {
	token, err := secret("BM_ZEPTOMAIL_TOKEN")
	if err != nil {
		return MailSettings{}, err
	}
	m := MailSettings{Token: token, From: get("BM_MAIL_FROM", ""), FromName: get("BM_MAIL_FROM_NAME", "BricksMela"),
		APIURL: get("BM_MAIL_API_URL", "")}
	if m.Token == "" {
		return m, errors.New("BM_ZEPTOMAIL_TOKEN is required")
	}
	if m.From == "" {
		return m, errors.New("BM_MAIL_FROM is required")
	}
	if m.APIURL != "" && !strings.HasPrefix(m.APIURL, "https://") {
		return m, errors.New("BM_MAIL_API_URL must be an https address")
	}
	return m, nil
}

// Services that BM_PROVIDERS_LATER can name.
const (
	ProviderWhatsApp = "whatsapp"
	ProviderPayments = "payments"
)

// Later reports whether the service was set aside to be connected later.
func (c *Config) Later(provider string) bool { return slices.Contains(c.ProvidersLater, provider) }

// productionChecks refuses insecure or incomplete production configuration
// rather than discovering it from a failed user request.
func (c *Config) productionChecks() []error {
	var errs []error
	for _, p := range c.ProvidersLater {
		if p != ProviderWhatsApp && p != ProviderPayments {
			errs = append(errs, fmt.Errorf("BM_PROVIDERS_LATER %q is not a service that can wait (whatsapp or payments)", p))
		}
	}
	need := map[string]string{
		"BM_PUBLIC_BASE_URL":          c.PublicBaseURL,
		"BM_WEBSITE_BASE_URL":         c.WebsiteBaseURL,
		"BM_APPCHECK_PROJECT_NUMBER":  c.AppCheckProjectNumber,
		"BM_ZEPTOMAIL_TOKEN":          c.ZeptoMailToken,
		"BM_MAIL_FROM":                c.MailFrom,
		"BM_WHATSAPP_PHONE_NUMBER_ID": c.WhatsAppPhoneNumberID,
		"BM_WHATSAPP_TOKEN":           c.WhatsAppToken,
		"BM_WHATSAPP_TEMPLATE":        c.WhatsAppTemplate,
		"BM_R2_ACCOUNT_ID":            c.R2AccountID,
		"BM_R2_ACCESS_KEY":            c.R2AccessKey,
		"BM_R2_SECRET_KEY":            c.R2SecretKey,
		"BM_R2_PUBLIC_BUCKET":         c.R2PublicBucket,
		"BM_R2_PRIVATE_BUCKET":        c.R2PrivateBucket,
		"BM_R2_UPLOAD_BUCKET":         c.R2UploadBucket,
		"BM_CDN_BASE_URL":             c.CDNBaseURL,
		"BM_TURNSTILE_SECRET":         c.TurnstileSecret,
		"BM_FCM_PROJECT_ID":           c.FCMProjectID,
		"BM_PASSWORD_DENYLIST_FILE":   c.PasswordDenylistFile,
	}
	// A service set aside for later is left out whole, and it leaves the
	// list by being completed: a connected service is never still named.
	if c.Later(ProviderWhatsApp) {
		if c.WhatsAppPhoneNumberID != "" && c.WhatsAppToken != "" && c.WhatsAppTemplate != "" {
			errs = append(errs, errors.New("WhatsApp is connected: take whatsapp out of BM_PROVIDERS_LATER"))
		}
		delete(need, "BM_WHATSAPP_PHONE_NUMBER_ID")
		delete(need, "BM_WHATSAPP_TOKEN")
		delete(need, "BM_WHATSAPP_TEMPLATE")
	}
	for name, v := range need {
		if v == "" {
			errs = append(errs, fmt.Errorf("%s is required in production", name))
		}
	}
	if len(c.GoogleServiceAccount) == 0 {
		errs = append(errs, errors.New("BM_GOOGLE_SERVICE_ACCOUNT_JSON is required in production"))
	}
	if c.MailAPIURL != "" && !strings.HasPrefix(c.MailAPIURL, "https://") {
		errs = append(errs, errors.New("BM_MAIL_API_URL must be an https address"))
	}
	if !strings.HasPrefix(c.PublicBaseURL, "https://") {
		errs = append(errs, errors.New("BM_PUBLIC_BASE_URL must be https in production"))
	}
	if c.R2Endpoint != "" {
		errs = append(errs, errors.New("BM_R2_ENDPOINT override is for tests only"))
	}
	// The active gateway must be fully set up; a gateway is never half set
	// up or pointed at its sandbox.
	var gatewayReady bool
	var gatewayNeeds string
	switch c.PaymentGateway {
	case "cashfree":
		gatewayReady = c.CashfreeAppID != "" && c.CashfreeSecretKey != ""
		gatewayNeeds = "BM_CASHFREE_APP_ID and BM_CASHFREE_SECRET_KEY are required: Cashfree takes payments"
	case "razorpay":
		gatewayReady = c.RazorpayKeyID != "" && c.RazorpayKeySecret != "" && c.RazorpayWebhookSecret != ""
		gatewayNeeds = "BM_RAZORPAY_KEY_ID, BM_RAZORPAY_KEY_SECRET and BM_RAZORPAY_WEBHOOK_SECRET are required: Razorpay takes payments"
	default:
		errs = append(errs, fmt.Errorf("BM_PAYMENT_GATEWAY %q is not a payment gateway (cashfree or razorpay)", c.PaymentGateway))
	}
	switch {
	case gatewayNeeds == "":
	case c.Later(ProviderPayments) && gatewayReady:
		errs = append(errs, errors.New("the payment gateway is connected: take payments out of BM_PROVIDERS_LATER"))
	case !c.Later(ProviderPayments) && !gatewayReady:
		errs = append(errs, errors.New(gatewayNeeds))
	}
	if (c.CashfreeAppID == "") != (c.CashfreeSecretKey == "") {
		errs = append(errs, errors.New("BM_CASHFREE_APP_ID and BM_CASHFREE_SECRET_KEY are set together or not at all"))
	}
	if (c.RazorpayKeyID == "") != (c.RazorpayKeySecret == "") {
		errs = append(errs, errors.New("BM_RAZORPAY_KEY_ID and BM_RAZORPAY_KEY_SECRET are set together or not at all"))
	}
	if strings.Contains(c.CashfreeBaseURL, "sandbox") {
		errs = append(errs, errors.New("BM_CASHFREE_BASE_URL is the sandbox: not for production"))
	}
	return errs
}

func get(name, fallback string) string {
	if v, ok := os.LookupEnv(name); ok {
		return strings.TrimSpace(v)
	}
	return fallback
}

// secret reads NAME, or the file named by NAME_FILE (Docker secrets), so a
// secret never has to sit in the process environment of the host.
//
// A file that is named and cannot be read is an error: falling back to the
// environment would start the service without the secret the operator
// mounted, or with a stale one.
func secret(name string) (string, error) {
	if path := get(name+"_FILE", ""); path != "" {
		b, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- Docker secret path set by the operator
		if err != nil {
			return "", fmt.Errorf("%s_FILE cannot be read: %w", name, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return get(name, ""), nil
}

func list(name string) []string {
	var out []string
	for _, p := range strings.Split(get(name, ""), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func duration(name string, fallback time.Duration) time.Duration {
	if v := get(name, ""); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

func hexKey(name string, size int) ([]byte, error) {
	v, err := secret(name)
	if err != nil {
		return nil, err
	}
	b, err := hex.DecodeString(v)
	if err != nil || len(b) != size {
		return nil, fmt.Errorf("%s must be %d bytes of hex", name, size)
	}
	return b, nil
}

func b64Key(name string, size int) ([]byte, error) {
	v, err := secret(name)
	if err != nil {
		return nil, err
	}
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil || len(b) != size {
		return nil, fmt.Errorf("%s must be %d bytes of base64", name, size)
	}
	return b, nil
}
