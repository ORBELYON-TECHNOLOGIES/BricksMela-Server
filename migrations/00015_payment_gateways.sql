-- Provider-agnostic online payments and invoice delivery.
--
-- * An online order now records the gateway that took it ('razorpay',
--   'cashfree', ...) and the public checkout details the app opens. Refunds,
--   renewals and cancellations always go back to that gateway, whichever is
--   chosen for new payments later. The channel 'razorpay' becomes 'online'.
-- * Each invoice and credit note records when it was sent by email and by
--   WhatsApp, so a retried delivery job never sends it twice.

-- +goose Up
ALTER TABLE billing.orders DROP CONSTRAINT orders_channel_check;
UPDATE billing.orders SET channel = 'online' WHERE channel = 'razorpay';
ALTER TABLE billing.orders ADD CONSTRAINT orders_channel_check CHECK (channel IN ('online', 'googlePlay'));

ALTER TABLE billing.orders ADD COLUMN gateway text;
ALTER TABLE billing.orders ADD COLUMN checkout jsonb;
UPDATE billing.orders SET gateway = 'googlePlay' WHERE channel = 'googlePlay';
-- Every online order so far was Razorpay's, including auto-renew renewals,
-- which have no checkout of their own.
UPDATE billing.orders SET gateway = 'razorpay' WHERE channel = 'online' AND (total_paise > 0
    OR provider_order_id IS NOT NULL OR provider_subscription_id IS NOT NULL);
UPDATE billing.orders SET checkout = jsonb_strip_nulls(jsonb_build_object('gateway', 'razorpay',
        'orderRef', provider_order_id, 'subscriptionRef', provider_subscription_id))
WHERE gateway = 'razorpay' AND (provider_order_id IS NOT NULL OR provider_subscription_id IS NOT NULL);
-- A paid online order always has its gateway; free orders have none.
ALTER TABLE billing.orders ADD CONSTRAINT orders_gateway_check
    CHECK (gateway IS NOT NULL OR (channel = 'online' AND total_paise = 0));

ALTER TABLE billing.invoices ADD COLUMN emailed_at timestamptz;
ALTER TABLE billing.invoices ADD COLUMN whatsapp_sent_at timestamptz;
-- Invoices issued before delivery existed are not sent now.
UPDATE billing.invoices SET emailed_at = issued_at, whatsapp_sent_at = issued_at;

-- +goose Down
-- Before this migration every online order was Razorpay's: going back with
-- another gateway's orders would mislabel them, so it is refused.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM billing.orders WHERE gateway NOT IN ('razorpay', 'googlePlay')) THEN
        RAISE EXCEPTION 'orders taken by another gateway exist: cannot go back to Razorpay-only payments';
    END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE billing.invoices DROP COLUMN whatsapp_sent_at;
ALTER TABLE billing.invoices DROP COLUMN emailed_at;
ALTER TABLE billing.orders DROP CONSTRAINT orders_gateway_check;
ALTER TABLE billing.orders DROP COLUMN checkout;
ALTER TABLE billing.orders DROP COLUMN gateway;
ALTER TABLE billing.orders DROP CONSTRAINT orders_channel_check;
UPDATE billing.orders SET channel = 'razorpay' WHERE channel = 'online';
ALTER TABLE billing.orders ADD CONSTRAINT orders_channel_check CHECK (channel IN ('razorpay', 'googlePlay'));
