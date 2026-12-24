package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func baseEnv(t *testing.T) {
	t.Setenv("BM_ENV", "development")
	t.Setenv("BM_DATABASE_URL", "postgres://x@127.0.0.1/db")
	t.Setenv("BM_REDIS_URL", "redis://127.0.0.1:6379/0")
	t.Setenv("BM_TOKEN_SEED", strings.Repeat("ab", 32))
	t.Setenv("BM_FIELD_KEY", "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	t.Setenv("BM_INDEX_KEY", "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA=")
}

func TestLoadDevelopment(t *testing.T) {
	baseEnv(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.TokenSeed) != 32 || len(c.FieldKey) != 32 || c.HTTPAddr != ":8080" {
		t.Fatalf("config: %+v", c)
	}
}

func TestSecretsFromFiles(t *testing.T) {
	baseEnv(t)
	t.Setenv("BM_DATABASE_URL", "")
	f := filepath.Join(t.TempDir(), "db_url")
	if err := os.WriteFile(f, []byte("postgres://from-file/db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BM_DATABASE_URL_FILE", f)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DatabaseURL != "postgres://from-file/db" {
		t.Fatalf("secret file not read: %q", c.DatabaseURL)
	}
}

func TestBadKeysAreRefused(t *testing.T) {
	baseEnv(t)
	t.Setenv("BM_TOKEN_SEED", "short")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "BM_TOKEN_SEED") {
		t.Fatalf("short seed accepted: %v", err)
	}
}

// Production refuses to start without every provider and with test-only
// overrides (no silent half-configured launch).
func TestProductionRequiresEverything(t *testing.T) {
	baseEnv(t)
	t.Setenv("BM_ENV", "production")
	t.Setenv("BM_R2_ENDPOINT", "http://localhost:9000")
	_, err := Load()
	if err == nil {
		t.Fatal("incomplete production config accepted")
	}
	for _, name := range []string{"BM_ZEPTOMAIL_TOKEN", "BM_CASHFREE_SECRET_KEY", "BM_APPCHECK_PROJECT_NUMBER", "BM_R2_ENDPOINT override"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("missing check for %s", name)
		}
	}
	// Only the active gateway's keys are required: Razorpay is not in use.
	if strings.Contains(err.Error(), "BM_RAZORPAY") {
		t.Errorf("Razorpay keys required while Cashfree takes payments: %v", err)
	}
}

// A service named in BM_PROVIDERS_LATER may be missing in production; one
// that is not named must be complete, and a complete one is never named.
func TestProvidersSetAsideForLater(t *testing.T) {
	check := func(later string, set map[string]string) string {
		baseEnv(t)
		t.Setenv("BM_ENV", "production")
		t.Setenv("BM_PROVIDERS_LATER", later)
		for name, value := range set {
			t.Setenv(name, value)
		}
		_, err := Load()
		if err == nil {
			t.Fatal("incomplete production config accepted")
		}
		return err.Error()
	}
	whatsApp := map[string]string{"BM_WHATSAPP_PHONE_NUMBER_ID": "1", "BM_WHATSAPP_TOKEN": "t", "BM_WHATSAPP_TEMPLATE": "otp"}
	cashfree := map[string]string{"BM_CASHFREE_APP_ID": "app", "BM_CASHFREE_SECRET_KEY": "key"}

	none := check("", nil)
	if !strings.Contains(none, "BM_WHATSAPP_TOKEN") || !strings.Contains(none, "BM_CASHFREE_SECRET_KEY") {
		t.Errorf("nothing set aside, yet not required: %v", none)
	}
	both := check("whatsapp, payments", nil)
	if strings.Contains(both, "WHATSAPP") || strings.Contains(both, "CASHFREE") {
		t.Errorf("set aside, yet required: %v", both)
	}
	// Everything else is as strict as before.
	if !strings.Contains(both, "BM_ZEPTOMAIL_TOKEN") || !strings.Contains(both, "BM_FCM_PROJECT_ID") {
		t.Errorf("another service stopped being required: %v", both)
	}
	if one := check("whatsapp", nil); strings.Contains(one, "WHATSAPP") || !strings.Contains(one, "BM_CASHFREE_SECRET_KEY") {
		t.Errorf("only WhatsApp was set aside: %v", one)
	}
	if got := check("whatsapp", whatsApp); !strings.Contains(got, "take whatsapp out of BM_PROVIDERS_LATER") {
		t.Errorf("connected WhatsApp still named: %v", got)
	}
	if got := check("payments", cashfree); !strings.Contains(got, "take payments out of BM_PROVIDERS_LATER") {
		t.Errorf("connected gateway still named: %v", got)
	}
	if got := check("whatsapp,email", nil); !strings.Contains(got, `BM_PROVIDERS_LATER "email"`) {
		t.Errorf("email cannot wait: %v", got)
	}
}

// The active payment gateway decides which keys production needs; an
// unknown gateway is refused.
func TestProductionPaymentGateway(t *testing.T) {
	for _, c := range []struct{ gateway, want, notWant string }{
		{"razorpay", "BM_RAZORPAY_WEBHOOK_SECRET", "BM_CASHFREE_SECRET_KEY"},
		{"stripe", `BM_PAYMENT_GATEWAY "stripe"`, ""},
	} {
		baseEnv(t)
		t.Setenv("BM_ENV", "production")
		t.Setenv("BM_PAYMENT_GATEWAY", c.gateway)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), c.want) || (c.notWant != "" && strings.Contains(err.Error(), c.notWant)) {
			t.Errorf("%s: %v", c.gateway, err)
		}
	}
}

// A secret file that is named and cannot be read stops the start: the
// environment value is not used in its place.
func TestUnreadableSecretFileIsRefused(t *testing.T) {
	baseEnv(t)
	missing := filepath.Join(t.TempDir(), "not-mounted")
	t.Setenv("BM_CASHFREE_SECRET_KEY", "from-the-environment")
	t.Setenv("BM_CASHFREE_SECRET_KEY_FILE", missing)
	t.Setenv("BM_TOKEN_SEED_FILE", missing)
	_, err := Load()
	if err == nil {
		t.Fatal("a missing secret file was ignored")
	}
	for _, want := range []string{"BM_CASHFREE_SECRET_KEY_FILE cannot be read", "BM_TOKEN_SEED_FILE cannot be read"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error does not name the file: %v", err)
		}
	}
	if strings.Contains(err.Error(), "from-the-environment") {
		t.Fatal("the error shows a secret")
	}
}

// The version is BM_VERSION when the deployment gives one, and otherwise the
// version of the source tree the binary was built from (the VERSION file).
func TestVersionComesFromTheBuildUnlessGiven(t *testing.T) {
	baseEnv(t)
	built := BuildVersion()
	if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(built) {
		t.Fatalf("the VERSION file holds %q, not a version such as 1.0.0", built)
	}
	c, err := Load()
	if err != nil || c.Version != built {
		t.Fatalf("no BM_VERSION: version %q, built as %q, %v", c.Version, built, err)
	}
	// A deployment that names another version: reported as given, and the
	// binary still says what it was built as.
	const given = "0.0.0"
	t.Setenv("BM_VERSION", given)
	if c, err = Load(); err != nil || c.Version != given || BuildVersion() != built {
		t.Fatalf("BM_VERSION given: version %q, built as %q, %v", c.Version, BuildVersion(), err)
	}
}

// The schema commands read the database URL alone: in production they work
// with no provider configured, where Load refuses to start.
func TestDatabaseURLNeedsNothingElse(t *testing.T) {
	t.Setenv("BM_ENV", "production")
	f := filepath.Join(t.TempDir(), "db_owner_url")
	if err := os.WriteFile(f, []byte("postgres://owner@postgres/db\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BM_DATABASE_URL_FILE", f)
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted a production configuration with no provider")
	}
	url, err := DatabaseURL()
	if err != nil || url != "postgres://owner@postgres/db" {
		t.Fatalf("database URL %q, %v", url, err)
	}

	t.Setenv("BM_DATABASE_URL_FILE", filepath.Join(t.TempDir(), "not-mounted"))
	if _, err := DatabaseURL(); err == nil || !strings.Contains(err.Error(), "BM_DATABASE_URL_FILE cannot be read") {
		t.Fatalf("a missing file: %v", err)
	}
	t.Setenv("BM_DATABASE_URL_FILE", "")
	if _, err := DatabaseURL(); err == nil || !strings.Contains(err.Error(), "BM_DATABASE_URL is required") {
		t.Fatalf("no URL at all: %v", err)
	}
}

// The email settings load on their own, before the other providers exist.
func TestMailNeedsNothingElse(t *testing.T) {
	t.Setenv("BM_ENV", "production")
	f := filepath.Join(t.TempDir(), "zeptomail_token")
	if err := os.WriteFile(f, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BM_ZEPTOMAIL_TOKEN_FILE", f)
	t.Setenv("BM_MAIL_FROM", "no-reply@bricksmela.com")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted a production configuration with one provider")
	}
	m, err := Mail()
	if err != nil || m.Token != "tok" || m.From != "no-reply@bricksmela.com" || m.FromName != "BricksMela" || m.APIURL != "" {
		t.Fatalf("mail settings %+v, %v", m, err)
	}
	t.Setenv("BM_MAIL_API_URL", "http://cpaas.zoho.in/v1.1/email")
	if _, err := Mail(); err == nil || !strings.Contains(err.Error(), "BM_MAIL_API_URL must be an https address") {
		t.Fatalf("a plain http address: %v", err)
	}
	t.Setenv("BM_MAIL_API_URL", "https://cpaas.zoho.com/v1.1/email")
	if m, err := Mail(); err != nil || m.APIURL != "https://cpaas.zoho.com/v1.1/email" {
		t.Fatalf("another host: %+v, %v", m, err)
	}
	t.Setenv("BM_MAIL_FROM", "")
	if _, err := Mail(); err == nil || !strings.Contains(err.Error(), "BM_MAIL_FROM is required") {
		t.Fatalf("no sender: %v", err)
	}
	t.Setenv("BM_MAIL_FROM", "no-reply@bricksmela.com")
	t.Setenv("BM_ZEPTOMAIL_TOKEN_FILE", filepath.Join(t.TempDir(), "not-mounted"))
	if _, err := Mail(); err == nil || !strings.Contains(err.Error(), "BM_ZEPTOMAIL_TOKEN_FILE cannot be read") {
		t.Fatalf("a missing file: %v", err)
	}
	t.Setenv("BM_ZEPTOMAIL_TOKEN_FILE", "")
	if _, err := Mail(); err == nil || !strings.Contains(err.Error(), "BM_ZEPTOMAIL_TOKEN is required") {
		t.Fatalf("no token: %v", err)
	}
}
