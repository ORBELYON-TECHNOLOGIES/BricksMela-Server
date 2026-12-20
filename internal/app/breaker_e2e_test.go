package app_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/breaker"
)

// A Cashfree outage: after five failed calls the breaker opens and further
// checkouts are refused at once, without calling Cashfree and without
// trying Razorpay; nothing is stored. When Cashfree is back and the open
// time has passed, the same buyer pays through Cashfree as before.
func TestPaymentBreakerOpensWithoutFallback(t *testing.T) {
	e := apptest.New(t)
	ctx := context.Background()
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	verifyWhatsApp(t, e, tenant, "9830011111")
	cashfree, razorpay := e.App.D.Breakers.Breaker("cashfree"), e.App.D.Breakers.Breaker("razorpay")
	metrics := func() string {
		var out bytes.Buffer
		e.App.Metrics.Write(&out)
		return out.String()
	}
	both := []string{"cashfree", "razorpay"} // this app build can open either screen

	e.Cashfree.Down = true
	before := e.Cashfree.Calls
	for i := range breaker.DefaultFailures {
		if r := order(t, tenant, "tenant30", false, both); r.Status != http.StatusServiceUnavailable {
			t.Fatalf("checkout %d during the outage: %s", i, r.Raw)
		}
	}
	reached := e.Cashfree.Calls - before
	if reached != breaker.DefaultFailures || !cashfree.Open() {
		t.Fatalf("after %d failed checkouts: Cashfree was called %d times, breaker open %v", breaker.DefaultFailures, reached, cashfree.Open())
	}
	for i := range 2 {
		if r := order(t, tenant, "tenant30", false, both); r.Status != http.StatusServiceUnavailable || r.Code() != "UNAVAILABLE" {
			t.Fatalf("checkout %d while the breaker is open: %s", i, r.Raw)
		}
	}
	if e.Cashfree.Calls-before != reached || cashfree.Rejected() != 2 {
		t.Fatalf("while open: Cashfree was called %d more times, %d refused", e.Cashfree.Calls-before-reached, cashfree.Rejected())
	}
	// No fallback: Razorpay was never asked, its own breaker is untouched,
	// and no order was stored.
	var orders int
	if err := e.App.D.Pool.QueryRow(ctx, `SELECT count(*) FROM billing.orders`).Scan(&orders); err != nil {
		t.Fatal(err)
	}
	if orders != 0 || e.Pay.Orders() != 0 || razorpay.Open() || razorpay.Rejected() != 0 {
		t.Fatalf("orders stored %d, Razorpay orders %d, Razorpay breaker open %v", orders, e.Pay.Orders(), razorpay.Open())
	}
	if m := metrics(); !strings.Contains(m, `bm_provider_breaker_open{provider="cashfree"} 1`) ||
		!strings.Contains(m, `bm_provider_breaker_open{provider="razorpay"} 0`) ||
		!strings.Contains(m, `bm_provider_breaker_opened_total{provider="cashfree"} 1`) ||
		!strings.Contains(m, `bm_provider_breaker_rejected_total{provider="cashfree"} 2`) {
		t.Fatalf("breaker metrics during the outage:\n%s", m)
	}

	// Cashfree is back, but the open time has not passed: still refused.
	e.Cashfree.Down = false
	if r := order(t, tenant, "tenant30", false, both); r.Status != http.StatusServiceUnavailable {
		t.Fatalf("before the open time passed: %s", r.Raw)
	}
	e.Advance(breaker.DefaultOpenFor + time.Second)
	o := order(t, tenant, "tenant30", false, both).Must(t, http.StatusOK)
	if o.Body["gateway"] != "cashfree" || cashfree.Open() {
		t.Fatalf("after the outage: gateway %v, breaker open %v", o.Body["gateway"], cashfree.Open())
	}
	if m := metrics(); !strings.Contains(m, `bm_provider_breaker_open{provider="cashfree"} 0`) {
		t.Fatalf("breaker metrics after the outage:\n%s", m)
	}
}
