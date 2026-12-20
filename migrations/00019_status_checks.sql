-- +goose Up
-- Status columns that held any text now accept only the values the code
-- writes (the same sets the server already checks before it writes), so a
-- wrong value can no longer be stored by a bug, a script or a manual fix.
-- Each ADD scans its table once while holding a lock; the tables are small
-- now. On a large table add the constraint NOT VALID and VALIDATE it in a
-- later, separate migration instead.
ALTER TABLE billing.orders
    ADD CONSTRAINT orders_state_check CHECK (state IN ('pending', 'success', 'failed', 'reconciliationRequired', 'refunded')),
    ADD CONSTRAINT orders_audience_check CHECK (audience IN ('publisher', 'tenant', 'boost'));
ALTER TABLE billing.order_events
    ADD CONSTRAINT order_events_state_check
    CHECK (state IN ('pending', 'success', 'failed', 'reconciliationRequired', 'refunded', 'duplicateReview'));
ALTER TABLE billing.payments
    ADD CONSTRAINT payments_status_check CHECK (status IN ('success', 'duplicateReview', 'refundPending', 'refunded'));
ALTER TABLE billing.ledger
    ADD CONSTRAINT ledger_kind_check CHECK (kind IN ('payment', 'refund', 'duplicateRefund'));

ALTER TABLE engagement.leads
    ADD CONSTRAINT leads_status_check
    CHECK (status IN ('fresh', 'contacted', 'visitScheduled', 'negotiation', 'converted', 'closed'));
ALTER TABLE engagement.lead_events
    ADD CONSTRAINT lead_events_status_check
    CHECK (status IN ('fresh', 'contacted', 'visitScheduled', 'negotiation', 'converted', 'closed'));

ALTER TABLE listing.listings
    ADD CONSTRAINT listings_status_check CHECK (status IN ('draft', 'pendingReview', 'changesRequested', 'live',
        'liveNotConfirmed', 'pausedNotConfirmed', 'pausedPlanExpired', 'pausedByPublisher', 'full', 'rented', 'suspended',
        'rejected', 'deleted')),
    ADD CONSTRAINT listings_previous_status_check CHECK (previous_status IN ('draft', 'pendingReview', 'changesRequested',
        'live', 'liveNotConfirmed', 'pausedNotConfirmed', 'pausedPlanExpired', 'pausedByPublisher', 'full', 'rented',
        'suspended', 'rejected', 'deleted'));
ALTER TABLE listing.history
    ADD CONSTRAINT history_to_status_check CHECK (to_status IN ('draft', 'pendingReview', 'changesRequested', 'live',
        'liveNotConfirmed', 'pausedNotConfirmed', 'pausedPlanExpired', 'pausedByPublisher', 'full', 'rented', 'suspended',
        'rejected', 'deleted')),
    ADD CONSTRAINT history_from_status_check CHECK (from_status IN ('draft', 'pendingReview', 'changesRequested', 'live',
        'liveNotConfirmed', 'pausedNotConfirmed', 'pausedPlanExpired', 'pausedByPublisher', 'full', 'rented', 'suspended',
        'rejected', 'deleted'));

ALTER TABLE support.tickets
    ADD CONSTRAINT tickets_status_check CHECK (status IN ('open', 'waitingForUser', 'resolved', 'closed'));
ALTER TABLE moderation.decisions
    ADD CONSTRAINT decisions_decision_check
    CHECK (decision IN ('approve', 'requestChanges', 'reject', 'askDocuments', 'suspend', 'banPublisher'));
ALTER TABLE admin.challenges
    ADD CONSTRAINT challenges_kind_check CHECK (kind IN ('phone', 'web'));
ALTER TABLE declaration.signatures
    ADD CONSTRAINT signatures_role_check CHECK (role IN ('owner', 'broker', 'tenant'));

-- +goose Down
ALTER TABLE declaration.signatures DROP CONSTRAINT signatures_role_check;
ALTER TABLE admin.challenges DROP CONSTRAINT challenges_kind_check;
ALTER TABLE moderation.decisions DROP CONSTRAINT decisions_decision_check;
ALTER TABLE support.tickets DROP CONSTRAINT tickets_status_check;
ALTER TABLE listing.history DROP CONSTRAINT history_from_status_check, DROP CONSTRAINT history_to_status_check;
ALTER TABLE listing.listings DROP CONSTRAINT listings_previous_status_check, DROP CONSTRAINT listings_status_check;
ALTER TABLE engagement.lead_events DROP CONSTRAINT lead_events_status_check;
ALTER TABLE engagement.leads DROP CONSTRAINT leads_status_check;
ALTER TABLE billing.ledger DROP CONSTRAINT ledger_kind_check;
ALTER TABLE billing.payments DROP CONSTRAINT payments_status_check;
ALTER TABLE billing.order_events DROP CONSTRAINT order_events_state_check;
ALTER TABLE billing.orders DROP CONSTRAINT orders_audience_check, DROP CONSTRAINT orders_state_check;
