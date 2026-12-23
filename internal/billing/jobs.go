package billing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/providers/payments"
)

// ExpireArgs ends plans whose last day has passed (run every minute, so
// access ends within a minute of expiry, ACCESS-02).
type ExpireArgs struct{}

func (ExpireArgs) Kind() string { return "billing.expire" }
func (ExpireArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, UniqueOpts: river.UniqueOpts{ByPeriod: 50 * time.Second}}
}

// ExpireWorker runs ExpireArgs jobs.
type ExpireWorker struct {
	river.WorkerDefaults[ExpireArgs]
	S *Service
}

func (w *ExpireWorker) Work(ctx context.Context, _ *river.Job[ExpireArgs]) error {
	s := w.S
	for {
		done := 0
		err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
			// The end rule is the last purchase's (BR-15): a plan bought with
			// auto-renew pauses its listings even after auto-renew was turned
			// off or a renewal failed; only a one-time plan deletes them.
			rows, err := tx.Query(ctx, `SELECT e.user_id::text, e.audience, coalesce(o.auto_renew, e.auto_renew)
				FROM billing.entitlements e LEFT JOIN billing.orders o ON o.id = e.source_order_id
				WHERE e.status = 'active' AND e.ends_at <= $1 ORDER BY e.ends_at LIMIT 200 FOR UPDATE OF e SKIP LOCKED`, s.d.Now())
			if err != nil {
				return err
			}
			type ending struct {
				user, audience string
				autoRenew      bool // bought with auto-renew, whether or not it still renews
			}
			var list []ending
			for rows.Next() {
				var e ending
				if err := rows.Scan(&e.user, &e.audience, &e.autoRenew); err != nil {
					rows.Close()
					return err
				}
				list = append(list, e)
			}
			rows.Close()
			for _, e := range list {
				if _, err := tx.Exec(ctx, `UPDATE billing.entitlements SET status = 'ended', updated_at = $3 WHERE user_id = $1 AND audience = $2`,
					e.user, e.audience, s.d.Now()); err != nil {
					return err
				}
				if e.audience == "publisher" && s.Hooks.Ended != nil {
					if err := s.Hooks.Ended(ctx, tx, e.user, e.autoRenew); err != nil {
						return err
					}
				}
				body := "Your plan has ended. Renew any time to continue."
				if e.audience == "publisher" && e.autoRenew {
					body = "Your plan has ended and your listings are paused. Renew to restore them."
				} else if e.audience == "publisher" {
					body = "Your plan has ended and its listings were removed. Buy a plan to list again."
				}
				if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: e.user, Type: "plan", Title: "Plan ended", Body: body}); err != nil {
					return err
				}
				if err := notify.UserEmailTx(ctx, s.d, tx, e.user, "Your BricksMela plan has ended", "Hello,\n\n"+body+"\n\nThank you for using BricksMela."); err != nil {
					return err
				}
			}
			done = len(list)
			return nil
		})
		if err != nil || done < 200 {
			return err
		}
	}
}

// RemindArgs sends renewal and expiry reminders 3 days and 1 day before the
// end (section 4.1, 4.3). Run daily at 10 am IST.
type RemindArgs struct{}

func (RemindArgs) Kind() string                 { return "billing.remind" }
func (RemindArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.QueueDefault} }

// RemindWorker runs RemindArgs jobs.
type RemindWorker struct {
	river.WorkerDefaults[RemindArgs]
	S *Service
}

func (w *RemindWorker) Work(ctx context.Context, _ *river.Job[RemindArgs]) error {
	s := w.S
	today := ist.Date(s.d.Now())
	for _, days := range []int{3, 1} {
		day := today.AddDate(0, 0, days)
		rows, err := s.d.Pool.Query(ctx, `SELECT user_id::text, audience, auto_renew, renewal_price_paise FROM billing.entitlements
			WHERE status = 'active' AND ends_at >= $1 AND ends_at < $2`, day, day.AddDate(0, 0, 1))
		if err != nil {
			return err
		}
		type r struct {
			user, audience string
			renew          bool
			price          *int64
		}
		var list []r
		for rows.Next() {
			var x r
			if err := rows.Scan(&x.user, &x.audience, &x.renew, &x.price); err != nil {
				rows.Close()
				return err
			}
			list = append(list, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, x := range list {
			when := "in 3 days"
			if days == 1 {
				when = "tomorrow"
			}
			body := "Your plan ends " + when + "."
			if x.renew && x.price != nil {
				total := *x.price + GST(*x.price, s.d.S().Int(settings.GSTRateBP))
				body = fmt.Sprintf("Your plan renews %s for %s including GST. You can turn auto-renew off in the app.", when, rupees(total))
			}
			// Exactly once (REL-01): the mark is written with the queued
			// notifications, so a retried job finds it and sends nothing again.
			key := day.Format(time.DateOnly) + ":" + strconv.Itoa(days)
			err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
				tag, err := tx.Exec(ctx, `UPDATE billing.entitlements SET reminded_for = $3
					WHERE user_id = $1 AND audience = $2 AND reminded_for IS DISTINCT FROM $3`, x.user, x.audience, key)
				if err != nil || tag.RowsAffected() == 0 {
					return err
				}
				if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: x.user, Type: "plan", Title: "Plan reminder", Body: body}); err != nil {
					return err
				}
				return notify.UserEmailTx(ctx, s.d, tx, x.user, "Your BricksMela plan", "Hello,\n\n"+body)
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// ReconcileArgs checks recent unpaid online orders with their gateway when no
// confirmation arrived (section 4.6). Run every 10 minutes.
type ReconcileArgs struct{}

func (ReconcileArgs) Kind() string { return "billing.reconcile" }
func (ReconcileArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, UniqueOpts: river.UniqueOpts{ByPeriod: 5 * time.Minute}}
}

// ReconcileWorker runs ReconcileArgs jobs.
type ReconcileWorker struct {
	river.WorkerDefaults[ReconcileArgs]
	S *Service
}

// Timeout allows a run eight minutes: it makes one gateway call per unpaid
// order, far past River's one-minute default for a job.
func (w *ReconcileWorker) Timeout(*river.Job[ReconcileArgs]) time.Duration { return 8 * time.Minute }

const (
	// reconcileBatch is how many unpaid orders one statement reads, and
	// reconcileBatches how many batches one run checks (a bound on its time).
	reconcileBatch   = 200
	reconcileBatches = 5
)

func (w *ReconcileWorker) Work(ctx context.Context, _ *river.Job[ReconcileArgs]) error {
	s := w.S
	down := map[string]bool{} // one unreachable gateway does not hold up the others
	for range reconcileBatches {
		read, checked, err := s.reconcileBatch(ctx, down)
		// A short batch was the last; a batch in which nothing could be
		// checked (its gateway is down) would be read again unchanged.
		if err != nil || read < reconcileBatch || checked == 0 {
			return err
		}
	}
	return nil
}

// reconcileBatch asks the gateways about the unpaid orders checked least
// recently, and reports how many it read and how many it checked. Every
// unpaid order of the last 25 hours gets its turn, however many abandoned
// checkouts are older than it: an order under an hour old is checked on every
// run, an older one (almost always abandoned) once an hour.
func (s *Service) reconcileBatch(ctx context.Context, down map[string]bool) (read, checked int, err error) {
	now := s.d.Now()
	// Failed orders too: the buyer may have paid on a second try.
	rows, err := s.d.Pool.Query(ctx, `SELECT id::text, gateway, provider_order_id, checkout FROM billing.orders
		WHERE state IN ('pending', 'failed') AND channel = 'online'
		AND (provider_order_id IS NOT NULL OR provider_subscription_id IS NOT NULL)
		AND created_at < $1 AND created_at > $2
		AND (reconciled_at IS NULL OR reconciled_at < CASE WHEN created_at > $3 THEN $4::timestamptz ELSE $3::timestamptz END)
		ORDER BY reconciled_at NULLS FIRST, created_at LIMIT $5`,
		now.Add(-2*time.Minute), now.Add(-25*time.Hour), now.Add(-time.Hour), now.Add(-5*time.Minute), reconcileBatch)
	if err != nil {
		return 0, 0, err
	}
	type unpaid struct {
		id, gateway string
		ref         *string
		checkout    payments.Checkout
	}
	var list []unpaid
	for rows.Next() {
		var p unpaid
		var checkout []byte
		if err := rows.Scan(&p.id, &p.gateway, &p.ref, &checkout); err != nil {
			rows.Close()
			return 0, 0, err
		}
		// An order with an unreadable checkout is still marked as checked
		// below, so it cannot hold the queue's place for ever.
		_ = json.Unmarshal(checkout, &p.checkout)
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	for _, p := range list {
		if down[p.gateway] {
			continue
		}
		if gw, ok := s.d.Gateways.Get(p.gateway); ok {
			// A one-time order lists its payments; a subscription's first
			// payment is what the gateway reports for its checkout.
			var pays []payments.Payment
			if p.ref != nil {
				pays, err = gw.OrderPayments(ctx, *p.ref)
			} else {
				pays, err = gw.Confirm(ctx, p.checkout, payments.Proof{})
			}
			if err != nil {
				slog.WarnContext(ctx, "reconcile: gateway unavailable", "gateway", p.gateway, "err", err)
				down[p.gateway] = true
				s.Counts.Reconciled.Inc("gatewayDown")
				continue
			}
			if err := s.applyPayments(ctx, p.id, p.gateway, pays); err != nil {
				return len(list), checked, err
			}
		}
		// Every order read here was unpaid: one that is paid now is a payment
		// neither the app nor a webhook had reported.
		var state string
		if err := s.d.Pool.QueryRow(ctx, `UPDATE billing.orders SET reconciled_at = $2 WHERE id = $1 RETURNING state`, p.id, now).
			Scan(&state); err != nil {
			return len(list), checked, err
		}
		checked++
		s.Counts.Reconciled.Inc("checked")
		switch state {
		case "success":
			s.Counts.Reconciled.Inc("paidFound")
		case "reconciliationRequired":
			s.Counts.Reconciled.Inc("reviewNeeded")
		}
	}
	return len(list), checked, nil
}

// DuplicateRefundArgs refunds a second verified payment for one order.
type DuplicateRefundArgs struct {
	OrderID     string `json:"orderId"`
	PaymentID   string `json:"paymentId"`
	Provider    string `json:"provider"`
	AmountPaise int64  `json:"amountPaise"`
}

func (DuplicateRefundArgs) Kind() string { return "billing.duplicateRefund" }
func (DuplicateRefundArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 12}
}

// DuplicateRefundWorker runs DuplicateRefundArgs jobs.
type DuplicateRefundWorker struct {
	river.WorkerDefaults[DuplicateRefundArgs]
	S *Service
}

// refundRef is a refund's idempotency reference for the gateway: the same
// refund always gets the same reference (at most 40 characters).
func refundRef(prefix string, parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return prefix + "_" + hex.EncodeToString(h.Sum(nil))[:32]
}

// refundReference is the reference a refund is made under at the gateway.
// The same reference always finds the same refund there, which is what makes
// a repeated attempt safe. A refund the gateway accepted and then did not
// pay (previous holds its ID) has to be made anew, so its reference includes
// that ID: without it the gateway would answer with the unpaid refund again.
func refundReference(prefix string, previous *string, parts ...string) string {
	if previous != nil && *previous != "" {
		parts = append(parts, *previous)
	}
	return refundRef(prefix, parts...)
}

// refundCallTimeout bounds the gateway calls of one refund approval. They
// are made inside the approval's transaction (the second factor, the refund
// and its bookkeeping stand or fall together), which holds a database
// connection and the locks on the refund and its order for as long as the
// gateway takes to answer. Approvals are rare and for staff only; this
// keeps one slow gateway from holding those locks for long, and ends the
// call before PostgreSQL would end the waiting transaction itself (the pool
// sets idle_in_transaction_session_timeout to 30 seconds). An approval cut
// short this way changes nothing and can be made again: the reference finds
// a refund the gateway did make.
const refundCallTimeout = 20 * time.Second

func (w *DuplicateRefundWorker) Work(ctx context.Context, job *river.Job[DuplicateRefundArgs]) error {
	s := w.S
	a := job.Args
	gw, ok := s.d.Gateways.Get(a.Provider)
	if !ok || !gw.Capabilities().Refunds {
		// Google Play refunds go through the Play Console: the Finance queue.
		what := "duplicate " + a.Provider + " payment "
		if a.Provider == "googlePlay" {
			what = "duplicate Google Play payment "
		}
		return s.queueRefund(ctx, a.OrderID, a.AmountPaise, what+a.PaymentID, a.PaymentID)
	}
	var orderRef, subRef *string
	if err := s.d.Pool.QueryRow(ctx, `SELECT provider_order_id, coalesce(provider_subscription_id, checkout->>'subscriptionRef')
		FROM billing.orders WHERE id = $1`, a.OrderID).Scan(&orderRef, &subRef); err != nil {
		return err
	}
	// The reference makes a retried job find the refund it already made.
	refundID, err := gw.Refund(ctx, payments.RefundRequest{OrderRef: deref(orderRef), SubscriptionRef: deref(subRef),
		PaymentID: a.PaymentID, AmountPaise: a.AmountPaise,
		Reference: refundRef("dup", a.OrderID, a.PaymentID)})
	if err != nil {
		var pe *payments.ProviderError
		if errors.As(err, &pe) && pe.Permanent() {
			return s.queueRefund(ctx, a.OrderID, a.AmountPaise, "automatic duplicate refund failed for "+a.PaymentID, a.PaymentID)
		}
		// The last attempt: the buyer's money never just stays with us
		// because a gateway was unreachable; Finance refunds it by hand.
		if job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts {
			return s.queueRefund(ctx, a.OrderID, a.AmountPaise, "automatic duplicate refund did not go through for "+a.PaymentID, a.PaymentID)
		}
		return err
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		// Only a payment still waiting for its refund moves on: a job run
		// again after its commit (or after the gateway's own refund event)
		// writes no second ledger line and sends no second notice.
		tag, err := tx.Exec(ctx, `UPDATE billing.payments SET status = 'refundPending' WHERE provider = $1 AND provider_payment_id = $2
			AND status = 'duplicateReview'`, a.Provider, a.PaymentID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := s.ledger(ctx, tx, a.OrderID, "duplicateRefund", -a.AmountPaise, refundID); err != nil {
			return err
		}
		db.AfterCommit(tx, func() { s.Counts.Refunds.Inc("paid") })
		var user string
		if err := tx.QueryRow(ctx, `SELECT user_id::text FROM billing.orders WHERE id = $1`, a.OrderID).Scan(&user); err != nil {
			return err
		}
		return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: user, Type: "refunds", Title: "Refund on the way",
			Body: "We received your payment twice. The extra payment is being refunded."})
	})
}

// queueRefund puts the refund of one duplicate payment in the Finance queue
// (refund permission). The payment is recorded with it: approving it refunds
// that payment only, and leaves the order and its plan as they are.
func (s *Service) queueRefund(ctx context.Context, orderID string, amount int64, reason, paymentID string) error {
	tag, err := s.d.Pool.Exec(ctx, `INSERT INTO billing.refunds (id, order_id, user_id, amount_paise, reason, status, requested_at, updated_at,
			provider_payment_id)
		SELECT $1, id, user_id, $2, $3, 'due', $4, $4, $6 FROM billing.orders WHERE id = $5
		ON CONFLICT (order_id, (coalesce(provider_payment_id, ''))) DO NOTHING`, ids.New(), amount, reason, s.d.Now(), orderID, paymentID)
	if err == nil && tag.RowsAffected() == 1 {
		s.Counts.Refunds.Inc("queued")
	}
	return err
}

// CancelSubscriptionArgs cancels a provider subscription after the request,
// at the gateway that created it (empty: jobs queued before gateways were
// recorded, looked up by the subscription).
type CancelSubscriptionArgs struct {
	SubscriptionID string `json:"subscriptionId"`
	Gateway        string `json:"gateway,omitempty"`
}

func (CancelSubscriptionArgs) Kind() string { return "billing.cancelSubscription" }
func (CancelSubscriptionArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 12}
}

// CancelSubscriptionWorker runs CancelSubscriptionArgs jobs.
type CancelSubscriptionWorker struct {
	river.WorkerDefaults[CancelSubscriptionArgs]
	S *Service
}

func (w *CancelSubscriptionWorker) Work(ctx context.Context, job *river.Job[CancelSubscriptionArgs]) error {
	gw, ok := w.S.d.Gateways.Get(job.Args.Gateway)
	if !ok {
		var err error
		if gw, err = w.S.subscriptionGateway(ctx, job.Args.SubscriptionID); err != nil {
			return err
		}
	}
	err := gw.CancelSubscription(ctx, job.Args.SubscriptionID)
	var pe *payments.ProviderError
	if errors.As(err, &pe) {
		switch pe.Status {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
			// The gateway has no mandate left to cancel: it was cancelled
			// already, it has completed, or it was never approved. Asking
			// again gives the same answer.
			slog.InfoContext(ctx, "mandate not cancelled: none in force at the gateway", "status", pe.Status)
			return nil
		}
	}
	return err
}

// Refunds (BR-17)

// RefundCheck runs after a rejection: a publisher plan is refunded in full
// (with a credit note) only if every listing submitted under it was rejected
// and none went live. The refund waits for a staff member with the refund
// permission.
func (s *Service) RefundCheck(ctx context.Context, tx pgx.Tx, publisherID string) error {
	var orderID string
	var amount int64
	var createdAt time.Time
	err := tx.QueryRow(ctx, `SELECT o.id::text, o.total_paise, o.created_at FROM billing.orders o
		WHERE o.user_id = $1 AND o.audience = 'publisher' AND o.state = 'success' AND o.total_paise > 0
		ORDER BY o.created_at DESC LIMIT 1`, publisherID).Scan(&orderID, &amount, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var submitted, rejected, everLive int
	if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE submitted_at >= $2),
			count(*) FILTER (WHERE submitted_at >= $2 AND status = 'rejected'),
			count(*) FILTER (WHERE published_at IS NOT NULL)
		FROM listing.listings WHERE publisher_id = $1`, publisherID, createdAt).Scan(&submitted, &rejected, &everLive); err != nil {
		return err
	}
	if submitted == 0 || rejected != submitted || everLive > 0 {
		return nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO billing.refunds (id, order_id, user_id, amount_paise, reason, status, requested_at, updated_at)
		VALUES ($1, $2, $3, $4, 'every listing under the plan was rejected', 'due', $5, $5)
		ON CONFLICT (order_id, (coalesce(provider_payment_id, ''))) DO NOTHING`,
		ids.New(), orderID, publisherID, amount, s.d.Now())
	if err == nil && tag.RowsAffected() == 1 {
		db.AfterCommit(tx, func() { s.Counts.Refunds.Inc("queued") })
	}
	return err
}

// Refund is a refund case for staff.
type Refund struct {
	ID          string    `json:"id"`
	UserName    string    `json:"userName"`
	PlanCode    string    `json:"planCode"`
	AmountPaise int64     `json:"amountPaise"`
	Status      string    `json:"status"`
	RequestedAt time.Time `json:"requestedAt"`
}

// Refunds lists the refunds for staff: those still due first, then the
// newest, at most 500.
func (s *Service) Refunds(ctx context.Context) ([]Refund, error) {
	rows, err := s.d.Pool.Query(ctx, `SELECT r.id::text, u.full_name, o.plan_code, r.amount_paise, r.status, r.requested_at
		FROM billing.refunds r JOIN billing.orders o ON o.id = r.order_id JOIN identity.users u ON u.id = r.user_id
		ORDER BY (r.status IN ('due', 'failed')) DESC, r.requested_at DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Refund{}
	for rows.Next() {
		var r Refund
		if err := rows.Scan(&r.ID, &r.UserName, &r.PlanCode, &r.AmountPaise, &r.Status, &r.RequestedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RefundNotMade is ApproveRefund's error when the gateway did not make the
// refund. Nothing was changed: the refund stays due, in the Finance queue,
// and approving it again is safe because the gateway is given the same
// reference. The caller rolls its transaction back, so a record of the
// attempt has to be written after that (the staff API writes an audit line).
type RefundNotMade struct{ err error }

func (e *RefundNotMade) Error() string { return e.err.Error() }
func (e *RefundNotMade) Unwrap() error { return e.err }

// refundNotMade counts and logs a refund the gateway did not make and gives
// the error to return.
func (s *Service) refundNotMade(ctx context.Context, refundID, gateway string, err error) error {
	s.Counts.Refunds.Inc("failed")
	slog.WarnContext(ctx, "refund not made at the gateway", "refund", refundID, "gateway", gateway, "err", err)
	return &RefundNotMade{err: providerError(err)}
}

// refundNotPaid handles a refund that the gateway accepted and later did not
// pay (it reports the refund cancelled or failed). Our records said paid and
// the buyer had been told the money was on its way. The refund goes back to
// the Finance queue as failed, the ledger takes the amount back, and the
// alert on failed refunds fires. Approving it again makes a new refund at
// the gateway (refundReference). A refund that was not paid is never left
// looking paid.
func (s *Service) refundNotPaid(ctx context.Context, gateway, gatewayRefundID, paymentID string) error {
	if gatewayRefundID == "" {
		return nil
	}
	changed := false
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		changed = false
		now := s.d.Now()
		var refundID, orderID, state string
		var amount int64
		var duplicate *string
		err := tx.QueryRow(ctx, `SELECT r.id::text, r.order_id::text, r.amount_paise, r.provider_payment_id, o.state
			FROM billing.refunds r JOIN billing.orders o ON o.id = r.order_id
			WHERE r.provider_refund_id = $1 AND r.status = 'paid' AND coalesce(o.gateway, $2) = $2
			FOR UPDATE OF r`, gatewayRefundID, gateway).Scan(&refundID, &orderID, &amount, &duplicate, &state)
		switch {
		case err == nil:
			// A refund staff approved: of an order, or of one duplicate payment.
			kind := "refund"
			if duplicate != nil {
				kind = "duplicateRefund"
				if _, err := tx.Exec(ctx, `UPDATE billing.payments SET status = 'duplicateReview' WHERE provider = $1
					AND provider_payment_id = $2 AND status = 'refundPending'`, gateway, *duplicate); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `UPDATE billing.refunds SET status = 'failed', updated_at = $2 WHERE id = $1`, refundID, now); err != nil {
				return err
			}
			if err := s.ledger(ctx, tx, orderID, kind, amount, "not paid: "+gatewayRefundID); err != nil {
				return err
			}
		case errors.Is(err, pgx.ErrNoRows):
			// An automatic refund of a duplicate payment has no refund of
			// its own in the queue yet: the payment waits for it. It gets
			// one now, already marked as not paid.
			if paymentID == "" {
				return nil
			}
			err := tx.QueryRow(ctx, `UPDATE billing.payments p SET status = 'duplicateReview' FROM billing.orders o
				WHERE o.id = p.order_id AND p.provider = $1 AND p.provider_payment_id = $2 AND p.status = 'refundPending'
				RETURNING p.order_id::text, p.amount_paise, o.state`, gateway, paymentID).Scan(&orderID, &amount, &state)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			refundID = ids.New()
			if _, err := tx.Exec(ctx, `INSERT INTO billing.refunds (id, order_id, user_id, amount_paise, reason, status, requested_at, updated_at,
					provider_payment_id, provider_refund_id)
				SELECT $1, id, user_id, $2, $3, 'failed', $4, $4, $5, $6 FROM billing.orders WHERE id = $7
				ON CONFLICT (order_id, (coalesce(provider_payment_id, ''))) DO UPDATE
					SET status = 'failed', provider_refund_id = excluded.provider_refund_id, updated_at = excluded.updated_at`,
				refundID, amount, "automatic refund of duplicate payment "+paymentID+" was not paid by the gateway", now,
				paymentID, gatewayRefundID, orderID); err != nil {
				return err
			}
			if err := s.ledger(ctx, tx, orderID, "duplicateRefund", amount, "not paid: "+gatewayRefundID); err != nil {
				return err
			}
		default:
			return err
		}
		changed = true
		return s.note(ctx, tx, orderID, state, "the gateway did not pay refund "+gatewayRefundID+": it is back in the Finance queue")
	})
	if err == nil && changed {
		s.Counts.Refunds.Inc("failed")
		slog.WarnContext(ctx, "a refund was not paid by the gateway", "gateway", gateway, "gatewayRefund", gatewayRefundID)
	}
	return err
}

// ApproveRefund pays a due refund through the provider, issues the credit
// note, ends the plan and records it in the ledger (J10). A refund that the
// gateway accepted and then did not pay (status failed) is paid again.
func (s *Service) ApproveRefund(ctx context.Context, tx pgx.Tx, staffID, refundID string) error {
	if !ids.Valid(refundID) {
		return apperr.New(apperr.NotFound)
	}
	var orderID, userID, status string
	var amount int64
	var duplicate *string // the duplicate payment this refund is for, if it is one
	var unpaid *string    // the gateway's refund that was accepted and then not paid, if there was one
	err := tx.QueryRow(ctx, `SELECT order_id::text, user_id::text, status, amount_paise, provider_payment_id, provider_refund_id
		FROM billing.refunds WHERE id = $1 FOR UPDATE`, refundID).Scan(&orderID, &userID, &status, &amount, &duplicate, &unpaid)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.New(apperr.NotFound)
	}
	if err != nil {
		return err
	}
	if status != "due" && status != "failed" {
		return apperr.Msg(apperr.Conflict, "This refund was already handled.")
	}
	o, err := s.lockOrder(ctx, tx, orderID)
	if err != nil {
		return err
	}
	if status != "failed" {
		unpaid = nil
	}
	if duplicate != nil {
		return s.approveDuplicateRefund(ctx, tx, staffID, refundID, o, *duplicate, amount, unpaid)
	}
	var paymentID, provider string
	if err := tx.QueryRow(ctx, `SELECT provider_payment_id, provider FROM billing.payments WHERE order_id = $1 AND status = 'success'
		ORDER BY created_at LIMIT 1`, orderID).Scan(&paymentID, &provider); err != nil {
		return err
	}
	now := s.d.Now()
	newStatus, providerRef := "approved", ""
	// Refunded at the gateway that took the payment; Google Play refunds are
	// made in the Play Console. The reference makes a retry safe.
	if gw, ok := s.d.Gateways.Get(provider); ok && gw.Capabilities().Refunds {
		callCtx, cancel := context.WithTimeout(ctx, refundCallTimeout)
		ref, err := gw.Refund(callCtx, payments.RefundRequest{OrderRef: deref(o.providerOrderID), SubscriptionRef: o.subscription(),
			PaymentID: paymentID, AmountPaise: amount,
			Reference: refundReference("rf", unpaid, refundID)})
		cancel()
		if err != nil {
			return s.refundNotMade(ctx, refundID, provider, err)
		}
		newStatus, providerRef = "paid", ref
	}
	if _, err := tx.Exec(ctx, `UPDATE billing.refunds SET status = $2, provider_refund_id = nullif($3, ''), approved_by = $4, updated_at = $5 WHERE id = $1`,
		refundID, newStatus, providerRef, staffID, now); err != nil {
		return err
	}
	if unpaid != nil {
		// Approved before, and the gateway did not pay it. The order, its
		// credit note and the plan were settled at that approval and stay
		// as they are; only the money is sent again. The ledger took the
		// amount back when the gateway reported the refund unpaid.
		if err := s.ledger(ctx, tx, orderID, "refund", -amount, providerRef); err != nil {
			return err
		}
		db.AfterCommit(tx, func() { s.Counts.Refunds.Inc(newStatus) })
		return s.note(ctx, tx, orderID, o.State, "refund "+refundID+" made again: the gateway had not paid refund "+*unpaid)
	}
	if _, err := tx.Exec(ctx, `UPDATE billing.orders SET state = 'refunded', updated_at = $2 WHERE id = $1`, orderID, now); err != nil {
		return err
	}
	if err := s.event(ctx, tx, orderID, "refunded", "refund "+refundID); err != nil {
		return err
	}
	if err := s.ledger(ctx, tx, orderID, "refund", -amount, providerRef); err != nil {
		return err
	}
	db.AfterCommit(tx, func() { s.Counts.Refunds.Inc(newStatus) })
	// A credit note against the tax invoice (online payments have one;
	// Google is the seller of record for Google Play).
	var invoice string
	if err := tx.QueryRow(ctx, `SELECT number FROM billing.invoices WHERE order_id = $1 AND NOT is_credit_note`, orderID).Scan(&invoice); err == nil {
		if err := s.issueInvoice(ctx, tx, o, true, invoice); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE billing.entitlements SET status = 'ended', auto_renew = false, updated_at = $3
		WHERE user_id = $1 AND audience = $2 AND source_order_id = $4`, userID, o.audience, now, orderID); err != nil {
		return err
	}
	// A refunded auto-renew plan must not be charged again next period: its
	// mandate is cancelled at the gateway that holds it.
	if sub := o.subscription(); sub != "" {
		if err := s.d.Jobs.InsertTx(ctx, tx, CancelSubscriptionArgs{SubscriptionID: sub, Gateway: deref(o.Gateway)}, nil); err != nil {
			return err
		}
	}
	return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: userID, Type: "refunds", Title: "Refund approved",
		Body: "Your refund of " + rupees(amount) + " is on its way. A credit note is in your invoices."})
}

// approveDuplicateRefund pays back one duplicate payment that the automatic
// refund could not (section 4.6): only that payment is refunded. The order,
// its invoice and the plan it bought stay as they are: the buyer paid twice
// and keeps what the first payment bought.
func (s *Service) approveDuplicateRefund(ctx context.Context, tx pgx.Tx, staffID, refundID string, o *Order, paymentID string, amount int64, unpaid *string) error {
	var provider, payStatus string
	err := tx.QueryRow(ctx, `SELECT provider, status FROM billing.payments WHERE order_id = $1 AND provider_payment_id = $2 FOR UPDATE`,
		o.ID, paymentID).Scan(&provider, &payStatus)
	if err != nil {
		return err
	}
	now := s.d.Now()
	newStatus, providerRef := "approved", ""
	// The same reference as the automatic refund: if that one did reach the
	// gateway after all, the gateway answers with it and pays nothing twice.
	if gw, ok := s.d.Gateways.Get(provider); ok && gw.Capabilities().Refunds && payStatus == "duplicateReview" {
		callCtx, cancel := context.WithTimeout(ctx, refundCallTimeout)
		ref, err := gw.Refund(callCtx, payments.RefundRequest{OrderRef: deref(o.providerOrderID), SubscriptionRef: o.subscription(),
			PaymentID: paymentID, AmountPaise: amount, Reference: refundReference("dup", unpaid, o.ID, paymentID)})
		cancel()
		if err != nil {
			return s.refundNotMade(ctx, refundID, provider, err)
		}
		newStatus, providerRef = "paid", ref
	}
	if _, err := tx.Exec(ctx, `UPDATE billing.refunds SET status = $2, provider_refund_id = nullif($3, ''), approved_by = $4, updated_at = $5 WHERE id = $1`,
		refundID, newStatus, providerRef, staffID, now); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE billing.payments SET status = 'refundPending' WHERE order_id = $1 AND provider_payment_id = $2
		AND status = 'duplicateReview'`, o.ID, paymentID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		if err := s.ledger(ctx, tx, o.ID, "duplicateRefund", -amount, providerRef); err != nil {
			return err
		}
	}
	db.AfterCommit(tx, func() { s.Counts.Refunds.Inc(newStatus) })
	if o.State == "reconciliationRequired" {
		// A held payment (Service.hold): it bought nothing, so with its
		// refund the order is closed.
		if _, err := tx.Exec(ctx, `UPDATE billing.orders SET state = 'refunded', updated_at = $2 WHERE id = $1`, o.ID, now); err != nil {
			return err
		}
		if err := s.event(ctx, tx, o.ID, "refunded", "payment "+paymentID+" refunded: refund "+refundID); err != nil {
			return err
		}
		return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: o.userID, Type: "refunds", Title: "Refund on the way",
			Body: "Your payment of " + rupees(amount) + " could not be used for your order and is being refunded."})
	}
	if err := s.note(ctx, tx, o.ID, o.State, "duplicate payment "+paymentID+" refunded: refund "+refundID); err != nil {
		return err
	}
	return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: o.userID, Type: "refunds", Title: "Refund on the way",
		Body: "We received your payment twice. The extra payment of " + rupees(amount) + " is being refunded."})
}

// PlayAcknowledgeArgs acknowledges a settled Google Play purchase. Google
// refunds a purchase that is not acknowledged within three days.
type PlayAcknowledgeArgs struct {
	OrderID string `json:"orderId"`
	Token   string `json:"token"`
}

func (PlayAcknowledgeArgs) Kind() string { return "billing.playAcknowledge" }

// InsertOpts allows 16 attempts: with River's backoff they span about two
// days, inside Google's three.
func (PlayAcknowledgeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault, MaxAttempts: 16}
}

// PlayAcknowledgeWorker runs PlayAcknowledgeArgs jobs.
type PlayAcknowledgeWorker struct {
	river.WorkerDefaults[PlayAcknowledgeArgs]
	S *Service
}

func (w *PlayAcknowledgeWorker) Work(ctx context.Context, job *river.Job[PlayAcknowledgeArgs]) error {
	s := w.S
	var autoRenew bool
	var product *string
	err := s.d.Pool.QueryRow(ctx, `SELECT auto_renew, play_product_id FROM billing.orders WHERE id = $1`, job.Args.OrderID).Scan(&autoRenew, &product)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && product == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	// Google is asked first: a purchase acknowledged already (by an earlier
	// attempt whose answer was lost) or no longer held is left alone.
	var pp payments.PlayPurchase
	if autoRenew {
		pp, err = s.d.Play.VerifySubscription(ctx, job.Args.Token)
	} else {
		pp, err = s.d.Play.VerifyProduct(ctx, *product, job.Args.Token)
	}
	if err != nil {
		return err
	}
	if !pp.Purchased || pp.Acknowledged {
		return nil
	}
	if autoRenew {
		return s.d.Play.AcknowledgeSubscription(ctx, *product, job.Args.Token)
	}
	return s.d.Play.AcknowledgeProduct(ctx, *product, job.Args.Token)
}
