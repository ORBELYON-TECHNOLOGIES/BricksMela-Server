// Package billing is plans, prices, promo codes, orders, payments (the
// payment gateway in service and Google Play), entitlements, GST invoices,
// credit notes and refunds (section 4, PLAN, PAY). Every amount is decided
// here in paise.
package billing

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ist"
)

// Entitlement is 'has an active plan', one row per user and audience
// (section 24; bm_api entitlementFromJson).
type Entitlement struct {
	Audience          string     `json:"audience"`
	Status            string     `json:"status"` // waiting, active, ended
	PlanDays          int        `json:"planDays"`
	AutoRenew         bool       `json:"autoRenew"`
	StartsAt          *time.Time `json:"startsAt"`
	EndsAt            *time.Time `json:"endsAt"`
	RenewalPricePaise *int64     `json:"renewalPricePaise"`

	pendingDays     int
	renewalPlanCode *string
	subscriptionID  *string
	sourceOrderID   string
}

// Entitlements reads and changes plans' effect.
type Entitlements struct {
	now func() time.Time
}

// NewEntitlements returns an Entitlements that reads the time from now.
func NewEntitlements(now func() time.Time) *Entitlements { return &Entitlements{now: now} }

// Get returns the user's entitlement for audience, or nil. A plan whose end
// has passed reads as ended at once, even before the expiry job runs
// (ACCESS-02: access ends within 1 minute of expiry).
func (e *Entitlements) Get(ctx context.Context, q db.Querier, userID, audience string) (*Entitlement, error) {
	ent := &Entitlement{Audience: audience}
	err := q.QueryRow(ctx, `SELECT status, plan_days, pending_days, auto_renew, starts_at, ends_at, renewal_price_paise,
			renewal_plan_code, subscription_id, source_order_id
		FROM billing.entitlements WHERE user_id = $1 AND audience = $2`, userID, audience).
		Scan(&ent.Status, &ent.PlanDays, &ent.pendingDays, &ent.AutoRenew, &ent.StartsAt, &ent.EndsAt,
			&ent.RenewalPricePaise, &ent.renewalPlanCode, &ent.subscriptionID, &ent.sourceOrderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if ent.Status == "active" && ent.EndsAt != nil && !ent.EndsAt.After(e.now()) {
		ent.Status = "ended"
	}
	if !ent.AutoRenew {
		ent.RenewalPricePaise = nil
	}
	return ent, nil
}

// Active reports an active plan right now.
func (e *Entitlements) Active(ctx context.Context, q db.Querier, userID, audience string) (bool, error) {
	ent, err := e.Get(ctx, q, userID, audience)
	return err == nil && ent != nil && ent.Status == "active", err
}

// PublisherCanSubmit reports a publisher plan that is active or waiting for
// its first live listing (BR-07).
func (e *Entitlements) PublisherCanSubmit(ctx context.Context, q db.Querier, userID string) (bool, error) {
	ent, err := e.Get(ctx, q, userID, "publisher")
	return err == nil && ent != nil && (ent.Status == "active" || ent.Status == "waiting"), err
}

// StartWaitingPublisher starts a waiting publisher plan when the first
// listing goes live: the plan's days start now (BR-07).
func (e *Entitlements) StartWaitingPublisher(ctx context.Context, tx pgx.Tx, userID string) error {
	now := e.now()
	var days, pending int
	err := tx.QueryRow(ctx, `SELECT plan_days, pending_days FROM billing.entitlements
		WHERE user_id = $1 AND audience = 'publisher' AND status = 'waiting' FOR UPDATE`, userID).Scan(&days, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE billing.entitlements SET status = 'active', starts_at = $2, ends_at = $3, pending_days = 0, updated_at = $2
		WHERE user_id = $1 AND audience = 'publisher'`, userID, now, ist.PlanEnd(now, days+pending))
	return err
}
