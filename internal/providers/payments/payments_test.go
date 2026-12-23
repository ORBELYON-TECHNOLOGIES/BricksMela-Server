package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func sign(secret, msg string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

func TestRazorpaySignatures(t *testing.T) {
	r := &Razorpay{KeyID: "kid", KeySecret: "ks", WebhookSecret: "ws"}
	order := Checkout{Gateway: "razorpay", OrderRef: "order_1"}
	if !r.verifyCheckout(order, Proof{PaymentID: "pay_1", Signature: sign("ks", "order_1|pay_1")}) {
		t.Fatal("a genuine checkout signature was refused")
	}
	sub := Checkout{Gateway: "razorpay", SubscriptionRef: "sub_1"}
	if !r.verifyCheckout(sub, Proof{PaymentID: "pay_1", Signature: sign("ks", "pay_1|sub_1")}) {
		t.Fatal("a genuine subscription signature was refused")
	}
	for name, ok := range map[string]bool{
		"swapped ids":     r.verifyCheckout(order, Proof{PaymentID: "pay_1", Signature: sign("ks", "pay_1|order_1")}),
		"other order":     r.verifyCheckout(Checkout{OrderRef: "order_2"}, Proof{PaymentID: "pay_1", Signature: sign("ks", "order_1|pay_1")}),
		"webhook secret":  r.verifyCheckout(order, Proof{PaymentID: "pay_1", Signature: sign("ws", "order_1|pay_1")}),
		"not hex":         r.verifyCheckout(order, Proof{PaymentID: "pay_1", Signature: "zz"}),
		"no order at all": r.verifyCheckout(Checkout{}, Proof{PaymentID: "pay_1", Signature: sign("ks", "|pay_1")}),
		"no secret":       (&Razorpay{}).verifyCheckout(order, Proof{PaymentID: "pay_1", Signature: sign("", "order_1|pay_1")}),
	} {
		if ok {
			t.Errorf("%s: accepted", name)
		}
	}
	// A bad proof is refused before Razorpay is asked anything.
	if _, err := r.Confirm(context.Background(), order, Proof{PaymentID: "pay_1", Signature: "00"}); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("bad proof: %v", err)
	}
	if pays, err := r.Confirm(context.Background(), order, Proof{}); pays != nil || err != nil {
		t.Fatalf("no proof yet must wait: %v %v", pays, err)
	}
}

func TestRazorpayWebhooks(t *testing.T) {
	r := &Razorpay{WebhookSecret: "ws"}
	body := []byte(`{"event":"subscription.charged","created_at":1767225600,"payload":{
		"subscription":{"entity":{"id":"sub_1"}},"payment":{"entity":{"id":"pay_9","amount":11800,"currency":"INR","status":"captured"}}}}`)
	h := http.Header{"X-Razorpay-Signature": {sign("ws", string(body))}, "X-Razorpay-Event-Id": {"evt_1"}}
	ev, err := r.Webhook(h, body)
	if err != nil || ev.Kind != EventSubscriptionCharged || ev.ID != "evt_1" || ev.Payment.SubscriptionRef != "sub_1" ||
		ev.Payment.Status != Paid || ev.Payment.AmountPaise != 11800 || ev.At.Unix() != 1767225600 {
		t.Fatalf("charged: %+v %v", ev, err)
	}
	for name, hdr := range map[string]http.Header{
		"edited body":  {"X-Razorpay-Signature": {sign("ws", string(body)+" ")}},
		"other secret": {"X-Razorpay-Signature": {sign("ks", string(body))}},
		"no signature": {},
	} {
		if _, err := r.Webhook(hdr, body); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := (&Razorpay{}).Webhook(h, body); !errors.Is(err, ErrBadSignature) {
		t.Fatal("a webhook must be refused when no secret is set")
	}
	for event, want := range map[string]EventKind{
		"payment.failed": EventPayment, "subscription.pending": EventRenewalFailed, "subscription.halted": EventSubscriptionEnded,
		"refund.processed": EventRefunded, "invoice.paid": EventIgnored,
	} {
		b := []byte(`{"event":"` + event + `","payload":{"refund":{"entity":{"id":"rfnd_1","payment_id":"pay_9"}},
			"payment":{"entity":{"id":"pay_9","status":"failed"}}}}`)
		ev, err := r.Webhook(http.Header{"X-Razorpay-Signature": {sign("ws", string(b))}}, b)
		if err != nil || ev.Kind != want || ev.ID == "" {
			t.Errorf("%s: %+v %v", event, ev, err)
		}
		if event == "refund.processed" && ev.RefundedPaymentID != "pay_9" {
			t.Errorf("refund names its payment: %+v", ev)
		}
		if event == "payment.failed" && ev.Payment.Status != Failed {
			t.Errorf("a failed payment: %+v", ev)
		}
	}
	// An authorised payment is a hold, not money taken: it stays pending
	// until Razorpay reports the capture.
	held := []byte(`{"event":"payment.authorized","payload":{"payment":{"entity":{"id":"pay_9","order_id":"order_9","amount":11800,
		"currency":"INR","status":"authorized"}}}}`)
	ev, err = r.Webhook(http.Header{"X-Razorpay-Signature": {sign("ws", string(held))}}, held)
	if err != nil || ev.Kind != EventPayment || ev.Payment.Status != Pending {
		t.Fatalf("an authorised payment: %+v %v", ev, err)
	}
}

func TestRazorpayCalls(t *testing.T) {
	var last map[string]any
	var path string
	refunds := []map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if u, p, ok := req.BasicAuth(); !ok || u != "kid" || p != "ks" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path = req.URL.Path
		last = nil
		_ = json.NewDecoder(req.Body).Decode(&last)
		switch {
		case strings.HasSuffix(path, "/fail"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"description":"customer@example.com card declined"}}`))
		case strings.HasSuffix(path, "/refunds"):
			_ = json.NewEncoder(w).Encode(map[string]any{"items": refunds})
		case strings.HasSuffix(path, "/refund"):
			id := fmt.Sprintf("rfnd_%d", len(refunds)+1)
			refunds = append(refunds, map[string]any{"id": id, "receipt": last["receipt"]})
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		case path == "/payments/pay_1":
			_, _ = w.Write([]byte(`{"id":"pay_1","order_id":"","amount":11800,"currency":"INR","status":"captured"}`))
		default:
			_, _ = w.Write([]byte(`{"id":"sub_1","items":[{"id":"pay_1","order_id":"order_9","status":"captured","amount":11800}]}`))
		}
	}))
	defer srv.Close()
	r := &Razorpay{KeyID: "kid", KeySecret: "ks", BaseURL: srv.URL}
	ctx := context.Background()
	co, err := r.CreateSubscription(ctx, SubscriptionRequest{Reference: "o1", PlanRef: "plan_1", Notes: map[string]string{"orderId": "o1"}})
	if err != nil || co.SubscriptionRef != "sub_1" || co.PublicKey != "kid" || co.Gateway != "razorpay" ||
		last["plan_id"] != "plan_1" || last["total_count"].(float64) != 120 {
		t.Fatalf("subscription: %+v %v %v", co, err, last)
	}
	// Confirming a subscription payment: the signature binds it to the subscription.
	pays, err := r.Confirm(ctx, co, Proof{PaymentID: "pay_1", Signature: sign("ks", "pay_1|sub_1")})
	if err != nil || len(pays) != 1 || pays[0].SubscriptionRef != "sub_1" || pays[0].Status != Paid {
		t.Fatalf("confirm subscription: %+v %v", pays, err)
	}
	if err := r.CancelSubscription(ctx, "sub_1"); err != nil || path != "/subscriptions/sub_1/cancel" || last["cancel_at_cycle_end"].(float64) != 1 {
		t.Fatalf("cancel: %v %s %v", err, path, last)
	}
	pays, err = r.OrderPayments(ctx, "order_9")
	if err != nil || len(pays) != 1 || pays[0].AmountPaise != 11800 || pays[0].OrderRef != "order_9" || path != "/orders/order_9/payments" {
		t.Fatalf("order payments: %v %v", pays, err)
	}
	// Refunds: the same reference twice refunds once.
	refundID, err := r.Refund(ctx, RefundRequest{PaymentID: "pay_1", AmountPaise: 500, Reference: "rf_abc"})
	if err != nil || refundID != "rfnd_1" || last["amount"].(float64) != 500 || last["receipt"] != "rf_abc" {
		t.Fatalf("refund: %v %v %v", refundID, err, last)
	}
	repeatID, err := r.Refund(ctx, RefundRequest{PaymentID: "pay_1", AmountPaise: 500, Reference: "rf_abc"})
	if err != nil || repeatID != refundID || len(refunds) != 1 {
		t.Fatalf("a repeated refund must not refund again: %v %v %d", repeatID, err, len(refunds))
	}
	if _, err := r.Refund(ctx, RefundRequest{PaymentID: "pay_1", AmountPaise: 1, Reference: strings.Repeat("x", 41)}); err == nil {
		t.Fatal("a reference Razorpay would refuse must fail before calling it")
	}
	_, err = r.Confirm(ctx, Checkout{OrderRef: "order_1"}, Proof{PaymentID: "fail", Signature: sign("ks", "order_1|fail")})
	var pe *ProviderError
	if !errors.As(err, &pe) || pe.Status != 500 || strings.Contains(err.Error(), "example.com") || pe.Permanent() {
		t.Fatalf("a provider error must keep only the status: %v", err)
	}
	if _, err := (&Razorpay{BaseURL: srv.URL}).CreateOrder(ctx, OrderRequest{AmountPaise: 1, Reference: "r"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatal("calls without keys must fail")
	}
}

func cfSign(secret, ts string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts))
	m.Write(body)
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

func TestCashfreeAmounts(t *testing.T) {
	for in, want := range map[int64]string{0: "0.00", 5: "0.05", 11800: "118.00", 123456789: "1234567.89"} {
		if got := rupees(in); string(got) != want {
			t.Errorf("rupees(%d) = %s", in, got)
		}
		if back, err := paise(rupees(in)); err != nil || back != in {
			t.Errorf("paise(rupees(%d)) = %d %v", in, back, err)
		}
	}
	for in, want := range map[string]int64{"118": 11800, "118.5": 11850, "0.07": 7} {
		if got, err := paise(json.Number(in)); err != nil || got != want {
			t.Errorf("paise(%s) = %d %v", in, got, err)
		}
	}
	for _, bad := range []string{"-1.00", "1.005", "", "1e3", "abc"} {
		if _, err := paise(json.Number(bad)); err == nil {
			t.Errorf("paise(%q) accepted", bad)
		}
	}
}

func TestCashfreeCalls(t *testing.T) {
	var last map[string]any
	var method, path string
	refunds := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("x-client-id") != "app" || req.Header.Get("x-client-secret") != "sk" || req.Header.Get("x-api-version") != "2026-01-01" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		method, path, last = req.Method, req.URL.Path, nil
		d := json.NewDecoder(req.Body)
		d.UseNumber()
		_ = d.Decode(&last)
		switch {
		case method == http.MethodPost && path == "/orders":
			_, _ = w.Write([]byte(`{"cf_order_id":"2149","order_id":"` + last["order_id"].(string) + `","payment_session_id":"session_x"}`))
		case method == http.MethodGet && path == "/orders/o1/payments":
			_, _ = w.Write([]byte(`[{"cf_payment_id":885,"order_id":"o1","payment_amount":118.00,"payment_currency":"INR","payment_status":"SUCCESS"},
				{"cf_payment_id":"886","payment_amount":118,"payment_currency":"INR","payment_status":"USER_DROPPED"}]`))
		case method == http.MethodGet && strings.HasPrefix(path, "/orders/o1/refunds/"):
			id, ok := refunds[strings.TrimPrefix(path, "/orders/o1/refunds/")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"cf_refund_id":"` + id + `"}`))
		case method == http.MethodPost && path == "/orders/o1/refunds":
			id := fmt.Sprintf("%d", 9000+len(refunds))
			refunds[last["refund_id"].(string)] = id
			_, _ = w.Write([]byte(`{"cf_refund_id":` + id + `}`))
		case method == http.MethodPost && path == "/subscriptions":
			_, _ = w.Write([]byte(`{"subscription_id":"` + last["subscription_id"].(string) + `","subscription_session_id":"sub_session_x","subscription_status":"INITIALIZED"}`))
		case method == http.MethodGet && path == "/subscriptions/s1/payments":
			_, _ = w.Write([]byte(`[{"cf_payment_id":"771","payment_id":"pid-auth","subscription_id":"s1","payment_type":"AUTH","payment_amount":118,"payment_status":"SUCCESS"},
				{"cf_payment_id":"772","payment_id":"pid-charge","subscription_id":"s1","payment_type":"CHARGE","payment_amount":118,"payment_status":"SUCCESS"}]`))
		case method == http.MethodPost && path == "/subscriptions/s1/manage":
			_, _ = w.Write([]byte(`{"subscription_id":"s1","subscription_status":"CANCELLED"}`))
		case method == http.MethodGet && strings.HasPrefix(path, "/subscriptions/s1/refunds/"):
			id, ok := refunds["s1/"+strings.TrimPrefix(path, "/subscriptions/s1/refunds/")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"cf_refund_id":"` + id + `"}`))
		case method == http.MethodPost && path == "/subscriptions/s1/refunds":
			id := fmt.Sprintf("%d", 9000+len(refunds))
			refunds["s1/"+last["refund_id"].(string)] = id
			_, _ = w.Write([]byte(`{"cf_refund_id":` + id + `}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c := &Cashfree{AppID: "app", SecretKey: "sk", BaseURL: srv.URL}
	ctx := context.Background()
	buyer := Customer{ID: "u1", Email: "a@b.co", Phone: "9830012345"}
	co, err := c.CreateOrder(ctx, OrderRequest{Reference: "o1", AmountPaise: 11800, Customer: buyer})
	cust, _ := last["customer_details"].(map[string]any)
	if err != nil || co.OrderRef != "o1" || co.Session != "session_x" || co.Gateway != "cashfree" || co.PublicKey != "" ||
		last["order_amount"] != json.Number("118.00") || last["order_currency"] != "INR" || cust["customer_phone"] != "9830012345" {
		t.Fatalf("order: %+v %v %v", co, err, last)
	}
	if _, err := c.CreateOrder(ctx, OrderRequest{Reference: "o2", AmountPaise: 1, Customer: Customer{ID: "u1"}}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("an order without a phone number must not reach Cashfree: %v", err)
	}
	pays, err := c.Confirm(ctx, co, Proof{})
	if err != nil || len(pays) != 2 || pays[0].ID != "885" || pays[0].AmountPaise != 11800 || pays[0].Status != Paid ||
		pays[1].Status != Failed || pays[1].OrderRef != "o1" {
		t.Fatalf("confirm: %+v %v", pays, err)
	}
	refundID, err := c.Refund(ctx, RefundRequest{OrderRef: "o1", PaymentID: "885", AmountPaise: 5000, Reference: "rf_1"})
	if err != nil || refundID != "9000" || last["refund_amount"] != json.Number("50.00") {
		t.Fatalf("refund: %v %v %v", refundID, err, last)
	}
	repeatID, err := c.Refund(ctx, RefundRequest{OrderRef: "o1", PaymentID: "885", AmountPaise: 5000, Reference: "rf_1"})
	if err != nil || repeatID != refundID || len(refunds) != 1 {
		t.Fatalf("a repeated refund must not refund again: %v %v", repeatID, err)
	}

	// Subscriptions: a mandate on an inline periodic plan whose
	// authorisation is the first payment (UPI and cards: eNACH cannot
	// authorise an amount).
	first := time.Date(2026, 12, 20, 4, 30, 0, 0, time.UTC)
	co, err = c.CreateSubscription(ctx, SubscriptionRequest{Reference: "s1", PlanName: "BricksMela tenant30", AmountPaise: 11800,
		RenewalPaise: 11800, IntervalDays: 30, FirstRenewal: first, Customer: buyer})
	plan, _ := last["plan_details"].(map[string]any)
	auth, _ := last["authorization_details"].(map[string]any)
	if err != nil || co.SubscriptionRef != "s1" || co.Session != "sub_session_x" || co.Gateway != "cashfree" ||
		plan["plan_type"] != "PERIODIC" || plan["plan_amount"] != json.Number("118.00") || plan["plan_intervals"] != json.Number("30") ||
		plan["plan_interval_type"] != "DAY" || auth["authorization_amount"] != json.Number("118.00") || auth["authorization_amount_refund"] != false ||
		fmt.Sprint(auth["payment_methods"]) != "[upi card]" || last["subscription_first_charge_time"] != "2026-12-20T04:30:00Z" {
		t.Fatalf("subscription: %+v %v %v", co, err, last)
	}
	if _, err := c.CreateSubscription(ctx, SubscriptionRequest{Reference: "s2", AmountPaise: 1, RenewalPaise: 1, IntervalDays: 30,
		FirstRenewal: first, Customer: Customer{ID: "u1"}}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a mandate without a phone number must not reach Cashfree: %v", err)
	}
	// Confirming a mandate reads its authorisation only: charges are renewals.
	pays, err = c.Confirm(ctx, co, Proof{})
	if err != nil || len(pays) != 1 || pays[0].ID != "771" || pays[0].SubscriptionRef != "s1" || pays[0].AmountPaise != 11800 ||
		pays[0].Currency != "INR" || pays[0].Status != Paid {
		t.Fatalf("confirm mandate: %+v %v", pays, err)
	}
	// A subscription payment is refunded through its subscription, by its
	// merchant payment ID, idempotently.
	subscriptionRefundID, err := c.Refund(ctx, RefundRequest{SubscriptionRef: "s1", PaymentID: "772", AmountPaise: 11800, Reference: "rf_2"})
	if err != nil || last["payment_id"] != "pid-charge" || last["subscription_id"] != "s1" {
		t.Fatalf("subscription refund: %v %v %v", subscriptionRefundID, err, last)
	}
	if repeatSubscriptionID, err := c.Refund(ctx, RefundRequest{SubscriptionRef: "s1", PaymentID: "772", AmountPaise: 11800, Reference: "rf_2"}); err != nil || repeatSubscriptionID != subscriptionRefundID {
		t.Fatalf("a repeated subscription refund must not refund again: %v %v", repeatSubscriptionID, err)
	}
	if _, err := c.Refund(ctx, RefundRequest{SubscriptionRef: "s1", PaymentID: "999", AmountPaise: 1, Reference: "rf_3"}); err == nil {
		t.Fatal("refund of a payment not in the subscription")
	}
	if err := c.CancelSubscription(ctx, "s1"); err != nil || path != "/subscriptions/s1/manage" || last["action"] != "CANCEL" {
		t.Fatalf("cancel: %v %s %v", err, path, last)
	}
}

func TestCashfreeWebhooks(t *testing.T) {
	c := &Cashfree{AppID: "app", SecretKey: "sk"}
	body := []byte(`{"type":"PAYMENT_SUCCESS_WEBHOOK","data":{"order":{"order_id":"o1"},
		"payment":{"cf_payment_id":885,"payment_amount":118.00,"payment_currency":"INR","payment_status":"SUCCESS"}}}`)
	ts := "1767225600123"
	ev, err := c.Webhook(http.Header{"X-Webhook-Timestamp": {ts}, "X-Webhook-Signature": {cfSign("sk", ts, body)}}, body)
	if err != nil || ev.Kind != EventPayment || ev.Payment.OrderRef != "o1" || ev.Payment.AmountPaise != 11800 ||
		ev.Payment.Status != Paid || ev.At.UnixMilli() != 1767225600123 || ev.ID == "" {
		t.Fatalf("payment: %+v %v", ev, err)
	}
	for name, h := range map[string]http.Header{
		"edited body":     {"X-Webhook-Timestamp": {ts}, "X-Webhook-Signature": {cfSign("sk", ts, append(body, ' '))}},
		"other timestamp": {"X-Webhook-Timestamp": {"1767225600999"}, "X-Webhook-Signature": {cfSign("sk", ts, body)}},
		"other secret":    {"X-Webhook-Timestamp": {ts}, "X-Webhook-Signature": {cfSign("app", ts, body)}},
		"missing":         {},
	} {
		if _, err := c.Webhook(h, body); !errors.Is(err, ErrBadSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
	refund := []byte(`{"type":"REFUND_STATUS_WEBHOOK","data":{"refund":{"cf_refund_id":9000,"cf_payment_id":885,"refund_status":"SUCCESS"}}}`)
	ev, err = c.Webhook(http.Header{"X-Webhook-Timestamp": {ts}, "X-Webhook-Signature": {cfSign("sk", ts, refund)}}, refund)
	if err != nil || ev.Kind != EventRefunded || ev.RefundedPaymentID != "885" {
		t.Fatalf("refund: %+v %v", ev, err)
	}

	// Subscription events (shapes of Cashfree's 2026-01-01 samples).
	sub := func(raw string) Event {
		t.Helper()
		b := []byte(raw)
		ev, err := c.Webhook(http.Header{"X-Webhook-Timestamp": {ts}, "X-Webhook-Signature": {cfSign("sk", ts, b)}}, b)
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	pay := `"payment_id":"pid","cf_payment_id":"%s","subscription_id":"s1","payment_type":"%s","payment_amount":118.00,"payment_currency":"INR","payment_status":"%s"`
	for name, c := range map[string]struct {
		raw  string
		kind EventKind
	}{
		"authorised":       {`{"type":"SUBSCRIPTION_AUTH_STATUS","data":{` + fmt.Sprintf(pay, "771", "AUTH", "SUCCESS") + `}}`, EventSubscriptionCharged},
		"auth failed":      {`{"type":"SUBSCRIPTION_AUTH_STATUS","data":{` + fmt.Sprintf(pay, "771", "AUTH", "FAILED") + `}}`, EventSubscriptionCharged},
		"renewal":          {`{"type":"SUBSCRIPTION_PAYMENT_SUCCESS","data":{` + fmt.Sprintf(pay, "772", "CHARGE", "SUCCESS") + `}}`, EventSubscriptionCharged},
		"renewal failed":   {`{"type":"SUBSCRIPTION_PAYMENT_FAILED","data":{` + fmt.Sprintf(pay, "773", "CHARGE", "FAILED") + `}}`, EventRenewalFailed},
		"charge cancelled": {`{"type":"SUBSCRIPTION_PAYMENT_CANCELLED","data":{` + fmt.Sprintf(pay, "774", "CHARGE", "CANCELLED") + `}}`, EventIgnored},
	} {
		ev := sub(c.raw)
		if ev.Kind != c.kind || ev.SubscriptionRef != "s1" || ev.Payment.SubscriptionRef != "s1" || ev.Payment.AmountPaise != 11800 {
			t.Errorf("%s: %+v", name, ev)
		}
	}
	if ev := sub(`{"type":"SUBSCRIPTION_STATUS_CHANGED","data":{"subscription_details":{"subscription_id":"s1","subscription_status":"CUSTOMER_CANCELLED"}}}`); ev.Kind != EventSubscriptionEnded || ev.SubscriptionRef != "s1" {
		t.Fatalf("ended: %+v", ev)
	}
	if ev := sub(`{"type":"SUBSCRIPTION_STATUS_CHANGED","data":{"subscription_details":{"subscription_id":"s1","subscription_status":"ACTIVE"}}}`); ev.Kind != EventIgnored {
		t.Fatalf("active: %+v", ev)
	}
	if ev := sub(`{"type":"SUBSCRIPTION_REFUND_STATUS","data":{"payment_id":"pid","cf_payment_id":"772","refund_id":"rf_2","cf_refund_id":"9001","refund_status":"SUCCESS"}}`); ev.Kind != EventRefunded || ev.RefundedPaymentID != "772" {
		t.Fatalf("subscription refund: %+v", ev)
	}
	// Two events about the same payment in different states are different events.
	if sub(`{"type":"SUBSCRIPTION_AUTH_STATUS","data":{`+fmt.Sprintf(pay, "771", "AUTH", "PENDING")+`}}`).ID ==
		sub(`{"type":"SUBSCRIPTION_AUTH_STATUS","data":{`+fmt.Sprintf(pay, "771", "AUTH", "SUCCESS")+`}}`).ID {
		t.Fatal("event IDs must tell states apart")
	}
}

// stub is a gateway with fixed capabilities.
type stub struct {
	name string
	set  bool
}

func (s stub) Name() string               { return s.name }
func (s stub) Capabilities() Capabilities { return Capabilities{OneTime: true} }
func (s stub) Configured() bool           { return s.set }
func (s stub) CreateOrder(context.Context, OrderRequest) (Checkout, error) {
	return Checkout{}, nil
}
func (s stub) CreateSubscription(context.Context, SubscriptionRequest) (Checkout, error) {
	return Checkout{}, nil
}
func (s stub) CancelSubscription(context.Context, string) error { return nil }
func (s stub) Confirm(context.Context, Checkout, Proof) ([]Payment, error) {
	return nil, nil
}
func (s stub) OrderPayments(context.Context, string) ([]Payment, error) { return nil, nil }
func (s stub) Refund(context.Context, RefundRequest) (string, error)    { return "", nil }
func (s stub) Webhook(http.Header, []byte) (Event, error)               { return Event{}, nil }

// Only the active gateway takes new payments; the others still serve what
// they hold; an active gateway that is not set up takes nothing (no
// fallback).
func TestGateways(t *testing.T) {
	g := NewGateways("cashfree", stub{"cashfree", true}, stub{"razorpay", true})
	if a, ok := g.Active(); !ok || a.Name() != "cashfree" {
		t.Fatalf("active: %v %v", a, ok)
	}
	if r, ok := g.Get("razorpay"); !ok || r.Name() != "razorpay" {
		t.Fatal("existing Razorpay records must find their gateway")
	}
	if _, ok := NewGateways("cashfree", stub{"cashfree", false}, stub{"razorpay", true}).Active(); ok {
		t.Fatal("an active gateway without credentials must not take payments, and nothing else may")
	}
	if _, ok := NewGateways("juspay", stub{"cashfree", true}).Active(); ok {
		t.Fatal("an unknown active gateway takes nothing")
	}
	if _, ok := (*Gateways)(nil).Get("razorpay"); ok {
		t.Fatal("no gateways registered")
	}
}

func play(t *testing.T, handler http.HandlerFunc) *Play {
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &Play{PackageName: "com.bricksmela.app", BaseURL: srv.URL,
		Tokens: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"})}
}

func TestPlayPurchases(t *testing.T) {
	ctx := context.Background()
	if _, err := (&Play{}).VerifyProduct(ctx, "p", "t"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("unconfigured: %v", err)
	}
	for state, want := range map[int]bool{0: true, 1: false, 2: false} {
		p := play(t, func(w http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "Bearer tok" ||
				req.URL.Path != "/applications/com.bricksmela.app/purchases/products/tenant7/tokens/tk" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"orderId": "GPA.1", "purchaseState": state, "acknowledgementState": 1,
				"obfuscatedExternalAccountId": "acct"})
		})
		got, err := p.VerifyProduct(ctx, "tenant7", "tk")
		if err != nil || got.Purchased != want || !got.Acknowledged || got.ObfuscatedAccountID != "acct" {
			t.Errorf("state %d: %+v %v", state, got, err)
		}
	}
	// A failed check is never "purchased".
	failing := play(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGone) })
	if got, err := failing.VerifyProduct(ctx, "tenant7", "tk"); err == nil || got.Purchased {
		t.Fatalf("failed check: %+v %v", got, err)
	}
	if got, err := failing.VerifySubscription(ctx, "tk"); err == nil || got.Purchased {
		t.Fatalf("failed subscription check: %+v %v", got, err)
	}
	sub := play(t, func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, ":acknowledge") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write([]byte(`{"latestOrderId":"GPA.2","subscriptionState":"SUBSCRIPTION_STATE_IN_GRACE_PERIOD",
			"acknowledgementState":"ACKNOWLEDGEMENT_STATE_PENDING","externalAccountIdentifiers":{"obfuscatedExternalAccountId":"acct"},
			"lineItems":[{"productId":"tenant30","expiryTime":"2026-12-01T00:00:00Z","autoRenewingPlan":{"autoRenewEnabled":true}}]}`))
	})
	got, err := sub.VerifySubscription(ctx, "tk")
	if err != nil || !got.Purchased || got.Acknowledged || !got.AutoRenewing || got.ExpiryTime.Day() != 1 || got.ProductID != "tenant30" {
		t.Fatalf("subscription: %+v %v", got, err)
	}
	if err := sub.AcknowledgeSubscription(ctx, "tenant30", "tk"); err != nil {
		t.Fatal(err)
	}
	if err := sub.AcknowledgeProduct(ctx, "tenant7", "tk"); err != nil {
		t.Fatal(err)
	}
}
