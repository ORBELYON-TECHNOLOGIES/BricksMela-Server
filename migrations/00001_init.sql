-- BricksMela schema v1 (SRS section 24). One PostgreSQL schema per module
-- (section 21.2). All money in paise (bigint), all times timestamptz (UTC),
-- all IDs UUIDv7 made by the application.

-- +goose Up
CREATE EXTENSION IF NOT EXISTS postgis;
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE SCHEMA identity;
CREATE SCHEMA profile;
CREATE SCHEMA catalog;
CREATE SCHEMA listing;
CREATE SCHEMA media;
CREATE SCHEMA declaration;
CREATE SCHEMA moderation;
CREATE SCHEMA search;
CREATE SCHEMA engagement;
CREATE SCHEMA billing;
CREATE SCHEMA support;
CREATE SCHEMA content;
CREATE SCHEMA admin;
CREATE SCHEMA analytics;
CREATE SCHEMA privacy;

-- ------------------------------------------------------------------ identity

CREATE TABLE identity.users (
    id                    uuid PRIMARY KEY,
    role                  text NOT NULL CHECK (role IN ('owner', 'broker', 'tenant')),
    email                 text NOT NULL,
    email_verified_at     timestamptz,
    email_unreachable_at  timestamptz,
    full_name             text NOT NULL,
    password_hash         text,
    google_sub            text,
    status                text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'suspended', 'banned', 'deleted')),
    suspended_until       timestamptz,
    suspension_reason     text,
    promo_consent_at      timestamptz,
    accepted_terms_version int NOT NULL DEFAULT 0,
    accepted_terms_at     timestamptz,
    age_confirmed_at      timestamptz NOT NULL,
    created_at            timestamptz NOT NULL,
    updated_at            timestamptz NOT NULL,
    deleted_at            timestamptz
);
-- One email = one account (BR-04). Deleted accounts release the email.
CREATE UNIQUE INDEX users_email_live ON identity.users (email) WHERE status <> 'deleted';
CREATE UNIQUE INDEX users_google_live ON identity.users (google_sub) WHERE google_sub IS NOT NULL AND status <> 'deleted';
CREATE INDEX users_created ON identity.users (created_at DESC);
CREATE INDEX users_name_trgm ON identity.users USING gin (lower(full_name) gin_trgm_ops);

-- Banned emails and numbers can never sign up again (section 3.5); stored as
-- keyed hashes only.
CREATE TABLE identity.blocked_identities (
    kind       text NOT NULL CHECK (kind IN ('email', 'phone')),
    value_hash bytea NOT NULL,
    user_id    uuid NOT NULL,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (kind, value_hash)
);

-- One row per signed-in device (at most 2 per account, BR-36).
CREATE TABLE identity.sessions (
    id           uuid PRIMARY KEY,
    user_id      uuid NOT NULL REFERENCES identity.users (id),
    device_label text NOT NULL DEFAULT '',
    created_at   timestamptz NOT NULL,
    last_used_at timestamptz NOT NULL,
    expires_at   timestamptz NOT NULL,
    revoked_at   timestamptz,
    revoke_reason text
);
CREATE INDEX sessions_user_live ON identity.sessions (user_id, created_at) WHERE revoked_at IS NULL;

-- Refresh tokens are stored only as hashes and rotated on every use; a
-- token presented twice revokes its session (AUTH-05).
CREATE TABLE identity.refresh_tokens (
    token_hash bytea PRIMARY KEY,
    session_id uuid NOT NULL REFERENCES identity.sessions (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL,
    used_at    timestamptz
);
CREATE INDEX refresh_tokens_session ON identity.refresh_tokens (session_id);

-- One-time codes (email and WhatsApp), stored only as keyed hashes.
CREATE TABLE identity.otps (
    id          uuid PRIMARY KEY,
    purpose     text NOT NULL,
    target_hash bytea NOT NULL,
    code_hash   bytea NOT NULL,
    attempts    int NOT NULL DEFAULT 0,
    created_at  timestamptz NOT NULL,
    expires_at  timestamptz NOT NULL,
    consumed_at timestamptz
);
CREATE INDEX otps_target ON identity.otps (purpose, target_hash, created_at DESC);

-- WhatsApp numbers (encrypted, SEC-08); the server is the only source of
-- verification status (BR-33).
CREATE TABLE identity.numbers (
    user_id     uuid PRIMARY KEY REFERENCES identity.users (id),
    number_enc  bytea NOT NULL,
    number_hash bytea NOT NULL,
    channel     text NOT NULL DEFAULT 'whatsapp',
    verified_at timestamptz NOT NULL
);
CREATE INDEX numbers_hash ON identity.numbers (number_hash);

-- ------------------------------------------------------------------ profile

CREATE TABLE profile.devices (
    user_id    uuid NOT NULL REFERENCES identity.users (id),
    session_id uuid NOT NULL,
    push_token text NOT NULL,
    platform   text NOT NULL DEFAULT 'android',
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (session_id)
);
CREATE INDEX devices_user ON profile.devices (user_id);

CREATE TABLE profile.notification_prefs (
    user_id     uuid PRIMARY KEY REFERENCES identity.users (id),
    enabled     text[] NOT NULL,
    promotional boolean NOT NULL DEFAULT false,
    updated_at  timestamptz NOT NULL
);

-- ------------------------------------------------------------------ catalog

-- Amenities and furnishing items (Super Admin lists, section 7).
CREATE TABLE catalog.items (
    kind     text NOT NULL CHECK (kind IN ('amenity', 'furnishing')),
    code     text NOT NULL,
    label    text NOT NULL,
    position int NOT NULL DEFAULT 0,
    active   boolean NOT NULL DEFAULT true,
    PRIMARY KEY (kind, code)
);

-- India Post PIN code directory (OGD licence).
CREATE TABLE catalog.pincodes (
    pincode     text NOT NULL,
    office_name text NOT NULL,
    district    text NOT NULL,
    state       text NOT NULL,
    location    geography(Point, 4326),
    active      boolean NOT NULL DEFAULT true,
    PRIMARY KEY (pincode, office_name)
);

CREATE TABLE catalog.cities (
    id         uuid PRIMARY KEY,
    name       text NOT NULL,
    state      text NOT NULL,
    centre     geography(Point, 4326),
    popularity int NOT NULL DEFAULT 0,
    UNIQUE (name, state)
);

CREATE TABLE catalog.localities (
    id         uuid PRIMARY KEY,
    name       text NOT NULL,
    city_id    uuid NOT NULL REFERENCES catalog.cities (id),
    district   text NOT NULL DEFAULT '',
    pincodes   text[] NOT NULL DEFAULT '{}',
    centre     geography(Point, 4326) NOT NULL,
    popularity int NOT NULL DEFAULT 0,
    active     boolean NOT NULL DEFAULT true,
    updated_at timestamptz NOT NULL,
    UNIQUE (city_id, name)
);
CREATE INDEX localities_pincodes ON catalog.localities USING gin (pincodes);
CREATE INDEX localities_name_trgm ON catalog.localities USING gin (lower(name) gin_trgm_ops);

CREATE TABLE catalog.locality_aliases (
    id          uuid PRIMARY KEY,
    locality_id uuid NOT NULL REFERENCES catalog.localities (id) ON DELETE CASCADE,
    alias       text NOT NULL,
    kind        text NOT NULL CHECK (kind IN ('oldName', 'short', 'landmark', 'misspelling')),
    UNIQUE (locality_id, alias)
);
CREATE INDEX locality_aliases_trgm ON catalog.locality_aliases USING gin (lower(alias) gin_trgm_ops);

-- One version number for all location data: every API server checks this
-- single row to know when to reload its suggestion dictionary.
CREATE TABLE catalog.meta (
    id      boolean PRIMARY KEY DEFAULT true CHECK (id),
    version bigint NOT NULL
);
INSERT INTO catalog.meta (version) VALUES (1);

-- +goose StatementBegin
CREATE FUNCTION catalog.bump_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE catalog.meta SET version = version + 1;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER cities_version AFTER INSERT OR UPDATE OR DELETE ON catalog.cities
    FOR EACH STATEMENT EXECUTE FUNCTION catalog.bump_version();
CREATE TRIGGER localities_version AFTER INSERT OR UPDATE OR DELETE ON catalog.localities
    FOR EACH STATEMENT EXECUTE FUNCTION catalog.bump_version();
CREATE TRIGGER aliases_version AFTER INSERT OR UPDATE OR DELETE ON catalog.locality_aliases
    FOR EACH STATEMENT EXECUTE FUNCTION catalog.bump_version();
CREATE TRIGGER pincodes_version AFTER INSERT OR UPDATE OR DELETE ON catalog.pincodes
    FOR EACH STATEMENT EXECUTE FUNCTION catalog.bump_version();

-- ------------------------------------------------------------------ listing

CREATE TABLE listing.listings (
    id                 uuid PRIMARY KEY,
    publisher_id       uuid NOT NULL REFERENCES identity.users (id),
    publisher_role     text NOT NULL CHECK (publisher_role IN ('owner', 'broker', 'tenant')),
    category           text,
    status             text NOT NULL,
    previous_status    text,
    status_note        text,
    -- The 14-section form (typed sections, never free text for filters).
    content            jsonb NOT NULL,
    -- Edits to a published listing that need a new signature (section 5.8)
    -- wait here, unseen by tenants, until the publisher signs.
    pending_content    jsonb,
    name               text NOT NULL DEFAULT '',
    city               text NOT NULL DEFAULT '',
    state              text NOT NULL DEFAULT '',
    pincode            text NOT NULL DEFAULT '',
    locality_id        uuid,
    city_id            uuid,
    location           geography(Point, 4326),
    location_exact     boolean NOT NULL DEFAULT false,
    strength_pct       int NOT NULL DEFAULT 0,
    rating_avg         numeric(3, 2) NOT NULL DEFAULT 0,
    rating_count       int NOT NULL DEFAULT 0,
    created_at         timestamptz NOT NULL,
    updated_at         timestamptz NOT NULL,
    meaningful_update_at timestamptz NOT NULL,
    submitted_at       timestamptz,
    published_at       timestamptz,
    last_confirmed_at  timestamptz,
    reminder_sent_at   timestamptz,
    paused_until       timestamptz,
    duplicate_group    uuid,
    -- The free-preview cover copied to the public CDN bucket while Live.
    public_cover_key   text,
    version            int NOT NULL DEFAULT 1,
    deleted_at         timestamptz
);
CREATE INDEX listings_publisher ON listing.listings (publisher_id, created_at DESC) WHERE status <> 'deleted';
CREATE INDEX listings_status ON listing.listings (status);
CREATE INDEX listings_confirm ON listing.listings (last_confirmed_at) WHERE status IN ('live', 'liveNotConfirmed', 'pausedNotConfirmed');

CREATE TABLE listing.history (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    listing_id  uuid NOT NULL,
    from_status text,
    to_status   text NOT NULL,
    actor       text NOT NULL,
    note        text NOT NULL DEFAULT '',
    at          timestamptz NOT NULL
);
CREATE INDEX history_listing ON listing.history (listing_id, at);

-- ------------------------------------------------------------------ media

CREATE TABLE media.photos (
    id             uuid PRIMARY KEY,
    listing_id     uuid NOT NULL REFERENCES listing.listings (id) ON DELETE CASCADE,
    owner_id       uuid NOT NULL,
    label          text NOT NULL,
    upload_key     text NOT NULL,
    object_key     text,
    thumb_key      text,
    bytes          int NOT NULL CHECK (bytes > 0 AND bytes <= 102400),
    width          int,
    height         int,
    phash          bigint,
    blurhash       text,
    state          text NOT NULL DEFAULT 'awaitingUpload'
                   CHECK (state IN ('awaitingUpload', 'processing', 'ready', 'rejected')),
    safety_status  text NOT NULL DEFAULT 'pending' CHECK (safety_status IN ('pending', 'ok', 'flagged')),
    flag_reason    text,
    created_at     timestamptz NOT NULL,
    updated_at     timestamptz NOT NULL
);
CREATE INDEX photos_listing ON media.photos (listing_id);
CREATE INDEX photos_phash ON media.photos (phash) WHERE phash IS NOT NULL;

-- ------------------------------------------------------------------ declaration

CREATE TABLE declaration.texts (
    role          text NOT NULL CHECK (role IN ('owner', 'broker', 'tenant')),
    version       int NOT NULL,
    common        text[] NOT NULL,
    role_specific text NOT NULL,
    published_at  timestamptz NOT NULL,
    PRIMARY KEY (role, version)
);

-- Signed declarations are insert-only (section 24): no update or delete.
CREATE TABLE declaration.signatures (
    id              uuid PRIMARY KEY,
    listing_id      uuid NOT NULL,
    publisher_id    uuid NOT NULL,
    role            text NOT NULL,
    version         int NOT NULL,
    typed_name      text NOT NULL,
    signature_key   text NOT NULL,
    email           text NOT NULL,
    phone_masked    text NOT NULL,
    ip              text NOT NULL,
    device          text NOT NULL,
    signed_at       timestamptz NOT NULL,
    sha256          text NOT NULL
);
CREATE INDEX signatures_listing ON declaration.signatures (listing_id, signed_at DESC);

-- +goose StatementBegin
CREATE FUNCTION declaration.refuse_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'declaration records are insert-only';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER signatures_insert_only BEFORE UPDATE OR DELETE ON declaration.signatures
    FOR EACH ROW EXECUTE FUNCTION declaration.refuse_change();

-- ------------------------------------------------------------------ moderation

CREATE TABLE moderation.queue (
    listing_id   uuid PRIMARY KEY REFERENCES listing.listings (id) ON DELETE CASCADE,
    submitted_at timestamptz NOT NULL,
    flags        text[] NOT NULL DEFAULT '{}',
    auto_live_at timestamptz,
    claimed_by   uuid,
    claimed_at   timestamptz
);
CREATE INDEX queue_submitted ON moderation.queue (submitted_at);

CREATE TABLE moderation.decisions (
    id          uuid PRIMARY KEY,
    listing_id  uuid NOT NULL,
    staff_id    uuid,
    decision    text NOT NULL,
    reason_code text,
    message     text NOT NULL DEFAULT '',
    at          timestamptz NOT NULL
);
CREATE INDEX decisions_listing ON moderation.decisions (listing_id, at DESC);

-- ------------------------------------------------------------------ search

-- Search read model: one compact row per Live listing (section 21.4).
CREATE TABLE search.listing_search (
    listing_id        uuid PRIMARY KEY,
    publisher_id      uuid NOT NULL,
    publisher_role    text NOT NULL,
    category          text NOT NULL,
    city_id           uuid,
    city              text NOT NULL,
    locality_id       uuid,
    pincode           text NOT NULL,
    location          geography(Point, 4326) NOT NULL,
    location_exact    boolean NOT NULL,
    keywords          text NOT NULL,
    rent_paise        bigint,
    rent_is_from      boolean NOT NULL DEFAULT false,
    option_rents      bigint[] NOT NULL DEFAULT '{}',
    deposit_paise     bigint,
    move_in_paise     bigint,
    area_sqft         int,
    rent_per_sqft     numeric GENERATED ALWAYS AS (
        CASE WHEN area_sqft > 0 AND rent_paise IS NOT NULL THEN rent_paise::numeric / area_sqft END) STORED,
    bhk               text,
    sharing           text[] NOT NULL DEFAULT '{}',
    gender            text,
    preferences       text[] NOT NULL DEFAULT '{}',
    furnishing        text,
    meals             text[] NOT NULL DEFAULT '{}',
    diet              text,
    flags             text[] NOT NULL DEFAULT '{}',
    rating_avg        numeric(3, 2) NOT NULL DEFAULT 0,
    rating_count      int NOT NULL DEFAULT 0,
    photo_count       int NOT NULL DEFAULT 0,
    strength_pct      int NOT NULL DEFAULT 0,
    available_from    date,
    published_at      timestamptz NOT NULL,
    updated_at        timestamptz NOT NULL,
    not_confirmed     boolean NOT NULL DEFAULT false,
    featured_until    timestamptz,
    duplicate_group   uuid,
    -- The free-preview card fields only (BR-10).
    card              jsonb NOT NULL
);
CREATE INDEX ls_location ON search.listing_search USING gist (location);
CREATE INDEX ls_city_category_rent ON search.listing_search (city_id, category, rent_paise);
CREATE INDEX ls_city_published ON search.listing_search (city_id, published_at DESC, listing_id);
CREATE INDEX ls_locality ON search.listing_search (locality_id);
CREATE INDEX ls_pincode ON search.listing_search (pincode);
CREATE INDEX ls_flags ON search.listing_search USING gin (flags);
CREATE INDEX ls_keywords_trgm ON search.listing_search USING gin (keywords gin_trgm_ops);
CREATE INDEX ls_featured ON search.listing_search (city_id, featured_until) WHERE featured_until IS NOT NULL;

CREATE TABLE search.saved_searches (
    id         uuid PRIMARY KEY,
    user_id    uuid NOT NULL REFERENCES identity.users (id),
    query      jsonb NOT NULL,
    -- Where it searches, so a new listing is matched only against the saved
    -- searches around it (not every saved search in the country).
    city_id    uuid,
    centre     geography(Point, 4326),
    radius_km  int NOT NULL DEFAULT 5,
    created_at timestamptz NOT NULL,
    last_alert_at timestamptz
);
CREATE INDEX saved_searches_user ON search.saved_searches (user_id, created_at DESC);
CREATE INDEX saved_searches_city ON search.saved_searches (city_id) WHERE centre IS NULL;
CREATE INDEX saved_searches_centre ON search.saved_searches USING gist (centre);

CREATE TABLE search.recent_searches (
    user_id  uuid NOT NULL REFERENCES identity.users (id),
    place_id text NOT NULL,
    place    jsonb NOT NULL,
    at       timestamptz NOT NULL,
    PRIMARY KEY (user_id, place_id)
);

-- Search statistics without personal data (section 21.4 K, SEARCH zero results).
CREATE TABLE search.place_stats (
    day         date NOT NULL,
    place_id    text NOT NULL,
    city_id     uuid,
    searches    int NOT NULL DEFAULT 0,
    zero_results int NOT NULL DEFAULT 0,
    PRIMARY KEY (day, place_id)
);

-- Quick filter chips under the search box (Super Admin managed).
CREATE TABLE search.quick_chips (
    id       uuid PRIMARY KEY,
    label    text NOT NULL,
    filters  jsonb NOT NULL,
    position int NOT NULL DEFAULT 0,
    active   boolean NOT NULL DEFAULT true
);

-- ------------------------------------------------------------------ engagement

CREATE TABLE engagement.favourites (
    user_id    uuid NOT NULL REFERENCES identity.users (id),
    listing_id uuid NOT NULL REFERENCES listing.listings (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, listing_id)
);
CREATE INDEX favourites_listing ON engagement.favourites (listing_id);

CREATE TABLE engagement.recently_viewed (
    user_id    uuid NOT NULL REFERENCES identity.users (id),
    listing_id uuid NOT NULL REFERENCES listing.listings (id) ON DELETE CASCADE,
    viewed_at  timestamptz NOT NULL,
    PRIMARY KEY (user_id, listing_id)
);
CREATE INDEX recently_viewed_user ON engagement.recently_viewed (user_id, viewed_at DESC);

CREATE TABLE engagement.number_reveals (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id   uuid NOT NULL,
    listing_id  uuid NOT NULL,
    revealed_at timestamptz NOT NULL
);
CREATE INDEX number_reveals_tenant ON engagement.number_reveals (tenant_id, revealed_at DESC);

-- Leads: one active lead per tenant per listing (TAG-02).
CREATE TABLE engagement.leads (
    id              uuid PRIMARY KEY,
    tenant_id       uuid NOT NULL REFERENCES identity.users (id),
    listing_id      uuid NOT NULL REFERENCES listing.listings (id) ON DELETE CASCADE,
    publisher_id    uuid NOT NULL,
    room_option_id  text,
    room_option_label text,
    display_name    text NOT NULL,
    number_enc      bytea NOT NULL,
    share_call      boolean NOT NULL,
    share_whatsapp  boolean NOT NULL,
    message         text NOT NULL DEFAULT '',
    consent_at      timestamptz NOT NULL,
    status          text NOT NULL DEFAULT 'fresh',
    visit_at        timestamptz,
    owner_notes     text NOT NULL DEFAULT '',
    withdrawn_at    timestamptz,
    idempotency_key text NOT NULL,
    created_at      timestamptz NOT NULL,
    updated_at      timestamptz NOT NULL,
    CHECK (share_call OR share_whatsapp)
);
CREATE UNIQUE INDEX leads_one_active ON engagement.leads (tenant_id, listing_id) WHERE withdrawn_at IS NULL;
CREATE UNIQUE INDEX leads_idempotency ON engagement.leads (tenant_id, idempotency_key);
CREATE INDEX leads_publisher ON engagement.leads (publisher_id, created_at DESC) WHERE withdrawn_at IS NULL;

CREATE TABLE engagement.lead_events (
    id      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    lead_id uuid NOT NULL REFERENCES engagement.leads (id) ON DELETE CASCADE,
    status  text NOT NULL,
    at      timestamptz NOT NULL
);
CREATE INDEX lead_events_lead ON engagement.lead_events (lead_id, at);

-- Reviews: one per tenant per listing, deleted with the listing (BR-23).
CREATE TABLE engagement.reviews (
    id          uuid PRIMARY KEY,
    listing_id  uuid NOT NULL REFERENCES listing.listings (id) ON DELETE CASCADE,
    tenant_id   uuid NOT NULL REFERENCES identity.users (id),
    lead_id     uuid NOT NULL,
    stars       int NOT NULL CHECK (stars BETWEEN 1 AND 5),
    text        text NOT NULL DEFAULT '',
    status      text NOT NULL DEFAULT 'visible' CHECK (status IN ('visible', 'flagged', 'hidden')),
    reply_text  text,
    reply_at    timestamptz,
    reply_status text CHECK (reply_status IN ('visible', 'flagged', 'hidden')),
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL,
    UNIQUE (listing_id, tenant_id)
);
CREATE INDEX reviews_listing ON engagement.reviews (listing_id, created_at DESC);

CREATE TABLE engagement.reports (
    id          uuid PRIMARY KEY,
    target      text NOT NULL CHECK (target IN ('listing', 'review')),
    target_id   uuid NOT NULL,
    reporter_id uuid NOT NULL REFERENCES identity.users (id),
    reason      text NOT NULL,
    note        text NOT NULL DEFAULT '',
    status      text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'underReview', 'actionTaken', 'dismissed')),
    created_at  timestamptz NOT NULL,
    resolved_at timestamptz
);
CREATE UNIQUE INDEX reports_one_open ON engagement.reports (target, target_id, reporter_id) WHERE status IN ('open', 'underReview');
CREATE INDEX reports_target ON engagement.reports (target, target_id, created_at DESC);

-- ------------------------------------------------------------------ billing

CREATE TABLE billing.plans (
    code     text PRIMARY KEY,
    audience text NOT NULL CHECK (audience IN ('publisher', 'tenant', 'boost')),
    days     int NOT NULL CHECK (days > 0),
    play_product_id text NOT NULL DEFAULT '',
    razorpay_plan_id text NOT NULL DEFAULT '',
    active   boolean NOT NULL DEFAULT true
);

-- Prices are versioned and never edited in place (BR-09).
CREATE TABLE billing.prices (
    plan_code   text NOT NULL REFERENCES billing.plans (code),
    version     int NOT NULL,
    price_paise bigint NOT NULL CHECK (price_paise >= 0),
    shown_paise bigint NOT NULL CHECK (shown_paise >= 0),
    valid_from  timestamptz NOT NULL,
    created_by  uuid,
    play_synced boolean NOT NULL DEFAULT false,
    PRIMARY KEY (plan_code, version)
);

CREATE TABLE billing.promo_codes (
    code               text PRIMARY KEY,
    kind               text NOT NULL CHECK (kind IN ('percentOff', 'flatOff', 'extraDays', 'freeTrial')),
    value              int NOT NULL CHECK (value >= 0),
    starts_at          timestamptz,
    ends_at            timestamptz,
    total_limit        int,
    per_user_limit     int,
    first_purchase_only boolean NOT NULL DEFAULT false,
    min_payable_paise  bigint NOT NULL DEFAULT 0,
    plan_codes         text[] NOT NULL DEFAULT '{}',
    roles              text[] NOT NULL DEFAULT '{}',
    city_pincode_prefixes text[] NOT NULL DEFAULT '{}',
    paused             boolean NOT NULL DEFAULT false,
    used               int NOT NULL DEFAULT 0,
    created_at         timestamptz NOT NULL
);

CREATE TABLE billing.orders (
    id                   uuid PRIMARY KEY,
    user_id              uuid NOT NULL REFERENCES identity.users (id),
    plan_code            text NOT NULL REFERENCES billing.plans (code),
    audience             text NOT NULL,
    price_version        int NOT NULL,
    plan_days            int NOT NULL,
    base_paise           bigint NOT NULL,
    shown_paise          bigint NOT NULL,
    discount_paise       bigint NOT NULL DEFAULT 0,
    gst_paise            bigint NOT NULL,
    gst_rate_bp          int NOT NULL,
    total_paise          bigint NOT NULL,
    extra_days           int NOT NULL DEFAULT 0,
    promo_code           text,
    channel              text NOT NULL CHECK (channel IN ('razorpay', 'googlePlay')),
    auto_renew           boolean NOT NULL,
    state                text NOT NULL,
    billing_pincode      text,
    buyer_gstin          text,
    listing_id           uuid,
    provider_order_id    text UNIQUE,
    provider_subscription_id text UNIQUE,
    play_product_id      text,
    idempotency_key      text NOT NULL,
    fulfilled_at         timestamptz,
    created_at           timestamptz NOT NULL,
    updated_at           timestamptz NOT NULL,
    UNIQUE (user_id, idempotency_key)
);
CREATE INDEX orders_user ON billing.orders (user_id, created_at DESC);
CREATE INDEX orders_pending ON billing.orders (state, created_at) WHERE state = 'pending';

CREATE TABLE billing.order_events (
    id       bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    order_id uuid NOT NULL REFERENCES billing.orders (id),
    state    text NOT NULL,
    note     text NOT NULL DEFAULT '',
    at       timestamptz NOT NULL
);
CREATE INDEX order_events_order ON billing.order_events (order_id, at);

-- Confirmed payments: the transaction reference is unique, so the same
-- payment can never be counted twice (section 4.6).
CREATE TABLE billing.payments (
    id                  uuid PRIMARY KEY,
    order_id            uuid NOT NULL REFERENCES billing.orders (id),
    provider            text NOT NULL,
    provider_payment_id text NOT NULL,
    amount_paise        bigint NOT NULL,
    status              text NOT NULL,
    created_at          timestamptz NOT NULL,
    UNIQUE (provider, provider_payment_id)
);

CREATE TABLE billing.redemptions (
    promo_code     text NOT NULL REFERENCES billing.promo_codes (code),
    order_id       uuid PRIMARY KEY REFERENCES billing.orders (id),
    user_id        uuid NOT NULL,
    discount_paise bigint NOT NULL,
    at             timestamptz NOT NULL
);
CREATE INDEX redemptions_user ON billing.redemptions (promo_code, user_id);

-- 'Has an active plan' has one source: one row per user and audience.
CREATE TABLE billing.entitlements (
    user_id            uuid NOT NULL REFERENCES identity.users (id),
    audience           text NOT NULL CHECK (audience IN ('publisher', 'tenant')),
    status             text NOT NULL CHECK (status IN ('waiting', 'active', 'ended')),
    plan_days          int NOT NULL,
    pending_days       int NOT NULL DEFAULT 0,
    auto_renew         boolean NOT NULL,
    starts_at          timestamptz,
    ends_at            timestamptz,
    renewal_price_paise bigint,
    renewal_plan_code  text,
    source_order_id    uuid NOT NULL,
    subscription_id    text,
    updated_at         timestamptz NOT NULL,
    PRIMARY KEY (user_id, audience)
);
CREATE INDEX entitlements_ending ON billing.entitlements (ends_at) WHERE status = 'active';

CREATE TABLE billing.boosts (
    id           uuid PRIMARY KEY,
    listing_id   uuid NOT NULL REFERENCES listing.listings (id) ON DELETE CASCADE,
    publisher_id uuid NOT NULL,
    order_id     uuid NOT NULL REFERENCES billing.orders (id),
    days         int NOT NULL,
    starts_at    timestamptz NOT NULL,
    ends_at      timestamptz NOT NULL,
    status       text NOT NULL CHECK (status IN ('active', 'ended', 'forfeited'))
);

-- Invoice numbers are sequential per financial year with no gaps (section 4.5).
CREATE TABLE billing.invoice_counters (
    financial_year text PRIMARY KEY,
    last_number    int NOT NULL
);

CREATE TABLE billing.invoices (
    number          text PRIMARY KEY,
    order_id        uuid NOT NULL REFERENCES billing.orders (id),
    user_id         uuid NOT NULL,
    is_credit_note  boolean NOT NULL DEFAULT false,
    refers_to       text,
    description     text NOT NULL,
    buyer_name      text NOT NULL,
    buyer_gstin     text,
    place_of_supply text NOT NULL,
    sac_code        text NOT NULL,
    seller_gstin    text NOT NULL,
    taxable_paise   bigint NOT NULL,
    cgst_paise      bigint NOT NULL,
    sgst_paise      bigint NOT NULL,
    igst_paise      bigint NOT NULL,
    total_paise     bigint NOT NULL,
    pdf_key         text,
    issued_at       timestamptz NOT NULL
);
CREATE INDEX invoices_user ON billing.invoices (user_id, issued_at DESC);
CREATE UNIQUE INDEX invoices_one_per_order ON billing.invoices (order_id, is_credit_note);

CREATE TABLE billing.refunds (
    id           uuid PRIMARY KEY,
    order_id     uuid NOT NULL REFERENCES billing.orders (id),
    user_id      uuid NOT NULL,
    amount_paise bigint NOT NULL,
    reason       text NOT NULL,
    status       text NOT NULL CHECK (status IN ('due', 'approved', 'paid', 'rejected', 'failed')),
    provider_refund_id text,
    approved_by  uuid,
    requested_at timestamptz NOT NULL,
    updated_at   timestamptz NOT NULL,
    UNIQUE (order_id)
);

-- Webhook de-duplication and replay protection (SEC-09).
CREATE TABLE billing.webhook_events (
    provider    text NOT NULL,
    event_id    text NOT NULL,
    received_at timestamptz NOT NULL,
    PRIMARY KEY (provider, event_id)
);

-- Money movements, insert-only.
CREATE TABLE billing.ledger (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    order_id     uuid NOT NULL,
    kind         text NOT NULL,
    amount_paise bigint NOT NULL,
    reference    text NOT NULL DEFAULT '',
    at           timestamptz NOT NULL
);

-- ------------------------------------------------------------------ support

CREATE TABLE support.tickets (
    id          uuid PRIMARY KEY,
    user_id     uuid REFERENCES identity.users (id),
    email       text NOT NULL DEFAULT '',
    category    text NOT NULL,
    status      text NOT NULL DEFAULT 'open',
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL,
    resolved_at timestamptz,
    idempotency_key text
);
CREATE INDEX tickets_user ON support.tickets (user_id, created_at DESC);
CREATE INDEX tickets_open ON support.tickets (status, updated_at);
CREATE UNIQUE INDEX tickets_idempotency ON support.tickets (user_id, idempotency_key) WHERE idempotency_key IS NOT NULL;

CREATE TABLE support.messages (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    ticket_id  uuid NOT NULL REFERENCES support.tickets (id) ON DELETE CASCADE,
    text       text NOT NULL,
    from_staff boolean NOT NULL,
    staff_id   uuid,
    at         timestamptz NOT NULL
);
CREATE INDEX messages_ticket ON support.messages (ticket_id, at);

-- ------------------------------------------------------------------ content

CREATE TABLE content.faq_articles (
    id         uuid PRIMARY KEY,
    category   text NOT NULL,
    question   text NOT NULL,
    answer     text NOT NULL,
    position   int NOT NULL DEFAULT 0,
    published  boolean NOT NULL DEFAULT false,
    updated_at timestamptz NOT NULL
);

CREATE TABLE content.legal_documents (
    type         text NOT NULL CHECK (type IN ('terms', 'privacy', 'refund')),
    version      int NOT NULL,
    title        text NOT NULL,
    sections     jsonb NOT NULL,
    material     boolean NOT NULL DEFAULT false,
    published_at timestamptz NOT NULL,
    PRIMARY KEY (type, version)
);

CREATE TABLE content.legal_acceptances (
    user_id     uuid NOT NULL REFERENCES identity.users (id),
    version     int NOT NULL,
    accepted_at timestamptz NOT NULL,
    PRIMARY KEY (user_id, version)
);

CREATE TABLE content.word_lists (
    kind   text NOT NULL CHECK (kind IN ('blocked', 'abusive')),
    phrase text NOT NULL,
    PRIMARY KEY (kind, phrase)
);

CREATE TABLE content.reason_codes (
    code     text PRIMARY KEY,
    label    text NOT NULL,
    decision text NOT NULL,
    position int NOT NULL DEFAULT 0,
    active   boolean NOT NULL DEFAULT true
);

-- ------------------------------------------------------------------ admin

CREATE TABLE admin.staff (
    id             uuid PRIMARY KEY,
    email          text NOT NULL,
    name           text NOT NULL,
    password_hash  text NOT NULL,
    totp_enc       bytea NOT NULL,
    totp_last_step bigint NOT NULL DEFAULT 0,
    is_super_admin boolean NOT NULL DEFAULT false,
    disabled       boolean NOT NULL DEFAULT false,
    -- A temporary password from account creation must be changed first.
    must_change_password boolean NOT NULL DEFAULT false,
    permissions    jsonb NOT NULL DEFAULT '{}',
    created_at     timestamptz NOT NULL,
    updated_at     timestamptz NOT NULL
);
CREATE UNIQUE INDEX staff_email ON admin.staff (lower(email));

-- +goose StatementBegin
-- Exactly two Super Admins may exist (section 3.4); a third cannot be made.
CREATE FUNCTION admin.limit_super_admins() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.is_super_admin AND (SELECT count(*) FROM admin.staff WHERE is_super_admin AND id <> NEW.id) >= 2 THEN
        RAISE EXCEPTION 'at most two Super Admins';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER staff_super_admin_limit BEFORE INSERT OR UPDATE ON admin.staff
    FOR EACH ROW EXECUTE FUNCTION admin.limit_super_admins();

CREATE TABLE admin.staff_sessions (
    id          uuid PRIMARY KEY,
    staff_id    uuid NOT NULL REFERENCES admin.staff (id),
    kind        text NOT NULL CHECK (kind IN ('phone', 'web')),
    -- Rotating refresh token: the current hash, and the previous one so a
    -- replayed token is recognised and revokes the session.
    refresh_hash  bytea NOT NULL,
    previous_hash bytea,
    created_at  timestamptz NOT NULL,
    expires_at  timestamptz NOT NULL,
    revoked_at  timestamptz
);
CREATE UNIQUE INDEX staff_sessions_refresh ON admin.staff_sessions (refresh_hash);
CREATE INDEX staff_sessions_staff ON admin.staff_sessions (staff_id) WHERE revoked_at IS NULL;

-- Password step passed, TOTP pending: a short-lived challenge.
CREATE TABLE admin.challenges (
    token_hash bytea PRIMARY KEY,
    staff_id   uuid NOT NULL REFERENCES admin.staff (id),
    kind       text NOT NULL,
    attempts   int NOT NULL DEFAULT 0,
    expires_at timestamptz NOT NULL
);

-- Every staff action: who, what, before / after, when and why (insert-only).
CREATE TABLE admin.audit_log (
    id       uuid PRIMARY KEY,
    staff_id uuid,
    action   text NOT NULL,
    target   text NOT NULL,
    reason   text NOT NULL DEFAULT '',
    before   jsonb,
    after    jsonb,
    at       timestamptz NOT NULL
);
CREATE INDEX audit_at ON admin.audit_log (at DESC);
CREATE TRIGGER audit_insert_only BEFORE UPDATE OR DELETE ON admin.audit_log
    FOR EACH ROW EXECUTE FUNCTION declaration.refuse_change();

CREATE TABLE admin.settings (
    key        text PRIMARY KEY,
    value      jsonb NOT NULL,
    updated_at timestamptz NOT NULL,
    updated_by uuid
);

-- ------------------------------------------------------------------ analytics

-- Counts only (BR-30): per listing per IST day.
CREATE TABLE analytics.daily_stats (
    listing_id     uuid NOT NULL,
    day            date NOT NULL,
    views          int NOT NULL DEFAULT 0,
    unique_viewers int NOT NULL DEFAULT 0,
    favourites     int NOT NULL DEFAULT 0,
    number_taps    int NOT NULL DEFAULT 0,
    tags           int NOT NULL DEFAULT 0,
    PRIMARY KEY (listing_id, day)
);

-- Unique-viewer counting: the viewer is an account ID or a hash of the app's
-- random install ID, never hardware or advertising IDs (section 24).
CREATE TABLE analytics.daily_viewers (
    listing_id uuid NOT NULL,
    day        date NOT NULL,
    viewer     bytea NOT NULL,
    PRIMARY KEY (listing_id, day, viewer)
);

-- ------------------------------------------------------------------ privacy

CREATE TABLE privacy.data_exports (
    id           uuid PRIMARY KEY,
    user_id      uuid NOT NULL,
    requested_by text NOT NULL DEFAULT 'user',
    status       text NOT NULL CHECK (status IN ('pending', 'ready', 'failed')),
    object_key   text,
    requested_at timestamptz NOT NULL,
    ready_at     timestamptz
);
CREATE INDEX data_exports_user ON privacy.data_exports (user_id, requested_at DESC);

-- +goose Down
DROP SCHEMA privacy, analytics, admin, content, support, billing, engagement, search, moderation,
    declaration, media, listing, catalog, profile, identity CASCADE;
