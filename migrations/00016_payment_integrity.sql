-- Payment integrity.
--
-- * Reconciliation remembers when it last asked the gateway about an unpaid
--   order, so every unpaid order gets its turn however many abandoned
--   checkouts are older than it. Its index now matches what it reads (the old
--   one covered pending orders only and was not used).
-- * A refund in the Finance queue can be for one duplicate payment of an
--   order: approving it refunds that payment only. An order can therefore
--   have its own refund and one per duplicate payment.
-- * Invoices and credit notes are numbered in their own series, each with no
--   gaps in a financial year. They shared one counter before, which left gaps
--   in both.

-- +goose Up
ALTER TABLE billing.orders ADD COLUMN reconciled_at timestamptz;
DROP INDEX billing.orders_pending;
CREATE INDEX orders_unpaid ON billing.orders (created_at) WHERE state IN ('pending', 'failed') AND channel = 'online';

ALTER TABLE billing.refunds ADD COLUMN provider_payment_id text;
ALTER TABLE billing.refunds DROP CONSTRAINT refunds_order_id_key;
CREATE UNIQUE INDEX refunds_one_per_payment ON billing.refunds (order_id, (coalesce(provider_payment_id, '')));

ALTER TABLE billing.invoice_counters ADD COLUMN series text NOT NULL DEFAULT 'invoice'
    CHECK (series IN ('invoice', 'creditNote'));
ALTER TABLE billing.invoice_counters DROP CONSTRAINT invoice_counters_pkey;
ALTER TABLE billing.invoice_counters ADD PRIMARY KEY (financial_year, series);
ALTER TABLE billing.invoice_counters ALTER COLUMN series DROP DEFAULT;
-- Credit notes issued so far took their numbers from the shared counter: the
-- credit-note series continues after the highest one of each year. A number
-- ends "/<financial year>/<six digits>".
INSERT INTO billing.invoice_counters (financial_year, series, last_number)
SELECT m[1], 'creditNote', max(m[2]::int)
FROM (SELECT regexp_match(number, '/([^/]+)/(\d+)$') AS m FROM billing.invoices WHERE is_credit_note) n
WHERE m IS NOT NULL
GROUP BY m[1];

-- +goose Down
-- One counter per year again: it continues after the higher of the two series,
-- so no number is issued twice.
UPDATE billing.invoice_counters c SET last_number = greatest(c.last_number, n.last_number)
FROM billing.invoice_counters n
WHERE c.series = 'invoice' AND n.series = 'creditNote' AND n.financial_year = c.financial_year;
INSERT INTO billing.invoice_counters (financial_year, series, last_number)
SELECT n.financial_year, 'invoice', n.last_number FROM billing.invoice_counters n
WHERE n.series = 'creditNote'
    AND NOT EXISTS (SELECT 1 FROM billing.invoice_counters c WHERE c.financial_year = n.financial_year AND c.series = 'invoice');
DELETE FROM billing.invoice_counters WHERE series = 'creditNote';
ALTER TABLE billing.invoice_counters DROP CONSTRAINT invoice_counters_pkey;
ALTER TABLE billing.invoice_counters DROP COLUMN series;
ALTER TABLE billing.invoice_counters ADD PRIMARY KEY (financial_year);

-- An order had at most one refund before: going back with a duplicate
-- payment's refund beside the order's own would lose one, so it is refused.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM billing.refunds GROUP BY order_id HAVING count(*) > 1) THEN
        RAISE EXCEPTION 'orders with more than one refund exist: cannot go back to one refund per order';
    END IF;
END $$;
-- +goose StatementEnd
DROP INDEX billing.refunds_one_per_payment;
ALTER TABLE billing.refunds ADD CONSTRAINT refunds_order_id_key UNIQUE (order_id);
ALTER TABLE billing.refunds DROP COLUMN provider_payment_id;

DROP INDEX billing.orders_unpaid;
CREATE INDEX orders_pending ON billing.orders (state, created_at) WHERE state = 'pending';
ALTER TABLE billing.orders DROP COLUMN reconciled_at;
