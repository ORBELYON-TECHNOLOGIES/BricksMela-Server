package app_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/providers/messaging"
	"bricksmela/backend/internal/providers/payments"
)

// TestWithoutWhatsAppAndGateway covers a server released with WhatsApp and
// the payment gateway set aside for later (BM_PROVIDERS_LATER): what depends
// on them says that it is not available, and the rest answers as usual.
func TestWithoutWhatsAppAndGateway(t *testing.T) {
	e := apptest.New(t)
	// The two services as the server builds them from empty settings.
	e.App.D.WhatsApp = &messaging.WhatsApp{}
	e.App.D.Gateways = payments.NewGateways("cashfree", &payments.Cashfree{})

	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	message := func(r *apptest.Response) string {
		t.Helper()
		if r.Status != http.StatusServiceUnavailable || r.Code() != "UNAVAILABLE" {
			t.Fatalf("status %d: %s", r.Status, r.Raw)
		}
		m, _ := r.Body["error"].(map[string]any)["message"].(string)
		return m
	}

	number := map[string]string{"number": "9123456780"}
	if m := message(tenant.Do(http.MethodPost, "/me/verify/whatsapp", number, apptest.Key())); !strings.Contains(m, "Number verification on WhatsApp is not available yet") {
		t.Errorf("number verification: %q", m)
	}
	// A code that was never sent is not counted against the number's daily
	// limit: once WhatsApp is connected and the wait between two requests
	// is over, the same number is served.
	e.App.D.WhatsApp = e.WA
	e.Advance(2 * time.Minute)
	tenant.Do(http.MethodPost, "/me/verify/whatsapp", number, apptest.Key()).Must(t, http.StatusNoContent)

	order := online(map[string]any{"planCode": "tenant30", "autoRenew": false})
	if m := message(tenant.Do(http.MethodPost, "/orders", order, apptest.Key())); !strings.Contains(m, "Online payment is not available") {
		t.Errorf("online payment: %q", m)
	}

	tenant.Do(http.MethodGet, "/me", nil, "").Must(t, http.StatusOK)
	e.Client("/v1").Do(http.MethodGet, "/config", nil, "").Must(t, http.StatusOK)
}
