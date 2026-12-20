-- Code-ready features (SRS part C, priority CR): SMS calling number
-- (AUTH-04) and DigiLocker e-KYC through Setu (MOD-05). Built, tested and
-- switched off until the Super Admin turns them on.

-- +goose Up

-- A separate calling number verified by SMS (AUTH-04, section 6.3). Until
-- one exists the verified WhatsApp number is used for calls too.
CREATE TABLE identity.calling_numbers (
    user_id     uuid PRIMARY KEY REFERENCES identity.users (id),
    number_enc  bytea NOT NULL,
    number_hash bytea NOT NULL,
    verified_at timestamptz NOT NULL
);
CREATE INDEX calling_numbers_hash ON identity.calling_numbers (number_hash);

-- A Tag made after a calling number was added shares it for calls; the
-- WhatsApp number stays in number_enc.
ALTER TABLE engagement.leads ADD COLUMN call_number_enc bytea;

-- e-KYC (MOD-05): the minimal result only - status, time, the last four
-- digits of the masked Aadhaar number and whether its name matched the
-- account. Never the Aadhaar number, date of birth, address or photo.
CREATE TABLE identity.kyc (
    user_id       uuid PRIMARY KEY REFERENCES identity.users (id),
    status        text NOT NULL CHECK (status IN ('pending', 'verified', 'nameMismatch', 'failed')),
    request_id    text NOT NULL,
    started_at    timestamptz NOT NULL,
    valid_until   timestamptz NOT NULL,
    verified_at   timestamptz,
    aadhaar_last4 text CHECK (aadhaar_last4 ~ '^[0-9]{4}$'),
    failure       text
);
CREATE UNIQUE INDEX kyc_request ON identity.kyc (request_id);

-- Email to support@ creates a ticket (SUP-02). The Message-ID makes a
-- redelivered email one ticket.
ALTER TABLE support.tickets ADD COLUMN source text NOT NULL DEFAULT 'app' CHECK (source IN ('app', 'email'));
ALTER TABLE support.tickets ADD COLUMN email_message_id text;
CREATE UNIQUE INDEX tickets_email_message ON support.tickets (email_message_id) WHERE email_message_id IS NOT NULL;

-- Monthly cost dashboard (COST-01): costs entered from provider invoices,
-- and provider usage counted by the system.
CREATE TABLE admin.monthly_costs (
    month        date NOT NULL CHECK (extract(day FROM month) = 1),
    item         text NOT NULL,
    amount_paise bigint NOT NULL CHECK (amount_paise >= 0),
    note         text NOT NULL DEFAULT '',
    updated_by   uuid,
    updated_at   timestamptz NOT NULL,
    PRIMARY KEY (month, item)
);
CREATE TABLE analytics.provider_usage (
    day   date NOT NULL,
    item  text NOT NULL,
    count bigint NOT NULL,
    PRIMARY KEY (day, item)
);
-- The thumbnail's size, for storage (MEDIA-05).
ALTER TABLE media.photos ADD COLUMN thumb_bytes int NOT NULL DEFAULT 0;

-- India Post marks offices Delivery / Non Delivery; PIN code centres use the
-- delivery offices, which the directory places far more reliably.
ALTER TABLE catalog.pincodes ADD COLUMN delivery boolean NOT NULL DEFAULT true;

-- +goose Down
ALTER TABLE catalog.pincodes DROP COLUMN delivery;
ALTER TABLE media.photos DROP COLUMN thumb_bytes;
DROP TABLE analytics.provider_usage;
DROP TABLE admin.monthly_costs;
DROP INDEX support.tickets_email_message;
ALTER TABLE support.tickets DROP COLUMN email_message_id;
ALTER TABLE support.tickets DROP COLUMN source;
DROP TABLE identity.kyc;
ALTER TABLE engagement.leads DROP COLUMN call_number_enc;
DROP TABLE identity.calling_numbers;
