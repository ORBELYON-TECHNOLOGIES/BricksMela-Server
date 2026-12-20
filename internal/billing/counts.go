package billing

import (
	"context"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/telemetry"
)

// Counts are this process's money events for /metrics (OBS-01): what the
// payment dashboards and alerts read. Every label value is a fixed word (an
// event, an outcome, a gateway's name); nothing about a buyer, an order or a
// payment is ever a label. An event inside a transaction is counted only
// after the transaction commits, so a rolled-back change is never counted.
// The zero value counts nothing.
type Counts struct {
	// Orders: created, paid, failed, reconciliationRequired, refunded,
	// duplicatePayment.
	Orders *telemetry.Counter
	// Ledger: paise added to the money trail by kind (payment, refund,
	// duplicateRefund); refunds are counted as positive amounts.
	Ledger *telemetry.Counter
	// Refunds: queued (waiting for Finance), paid (sent to the gateway),
	// approved (to be paid outside, as on Google Play), failed (the gateway
	// refused).
	Refunds *telemetry.Counter
	// Webhooks by gateway and outcome: processed, duplicate, ignored, stale,
	// badSignature, badRequest, rateLimited, failed.
	Webhooks *telemetry.Counter
	// Reconciled: checked, paidFound (a payment the app and the webhook had
	// not reported), reviewNeeded, gatewayDown.
	Reconciled *telemetry.Counter
}

// NewCounts registers the money counters.
func NewCounts(m *telemetry.Metrics) Counts {
	return Counts{
		Orders:     m.Counter("bm_orders_total", "Order events: created, paid, failed, reconciliationRequired, refunded, duplicatePayment.", "event"),
		Ledger:     m.Counter("bm_ledger_paise_total", "Paise added to the money trail, by kind; refunds as positive amounts.", "kind"),
		Refunds:    m.Counter("bm_refunds_total", "Refund cases: queued, paid, approved, failed.", "event"),
		Webhooks:   m.Counter("bm_payment_webhooks_total", "Payment webhooks by gateway and outcome.", "gateway", "outcome"),
		Reconciled: m.Counter("bm_reconciliation_orders_total", "Unpaid orders the reconciliation job asked the gateway about, by what it found.", "outcome"),
	}
}

// orderEvent names an order state as an event.
func orderEvent(state string) string {
	switch state {
	case "pending":
		return "created"
	case "success":
		return "paid"
	case "duplicateReview":
		return "duplicatePayment"
	}
	return state
}

// ledger adds a line to the money trail (insert-only, BR-17) and counts it
// once the transaction commits. amount is negative for a refund.
func (s *Service) ledger(ctx context.Context, tx pgx.Tx, orderID, kind string, amount int64, reference string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO billing.ledger (order_id, kind, amount_paise, reference, at) VALUES ($1, $2, $3, $4, $5)`,
		orderID, kind, amount, reference, s.d.Now()); err != nil {
		return err
	}
	db.AfterCommit(tx, func() { s.Counts.Ledger.Add(max(amount, -amount), kind) })
	return nil
}
