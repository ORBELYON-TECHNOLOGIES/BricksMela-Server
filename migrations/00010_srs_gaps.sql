-- Four SRS gaps found in the 24 Nov 2026 check.

-- +goose Up

-- MOD-04: duplicate detection compares listings in the same PIN code; it
-- used to scan every listing.
CREATE INDEX listings_pincode ON listing.listings (pincode);

-- LIST-10: nearby places typed by publishers (not picked from the BricksMela
-- place list) wait here for staff to curate them. One row per name and PIN
-- code; the listings that typed it are counted once each.
CREATE TABLE catalog.place_requests (
    id          uuid PRIMARY KEY,
    name        text NOT NULL,
    name_key    text NOT NULL,
    pincode     text NOT NULL DEFAULT '',
    city        text NOT NULL DEFAULT '',
    category    text NOT NULL,
    status      text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'added', 'dismissed')),
    decided_by  uuid,
    decided_at  timestamptz,
    created_at  timestamptz NOT NULL,
    updated_at  timestamptz NOT NULL,
    UNIQUE (name_key, pincode)
);
CREATE TABLE catalog.place_request_listings (
    request_id uuid NOT NULL REFERENCES catalog.place_requests (id) ON DELETE CASCADE,
    listing_id uuid NOT NULL,
    PRIMARY KEY (request_id, listing_id)
);
CREATE INDEX place_requests_open ON catalog.place_requests (updated_at DESC) WHERE status = 'open';

-- PRIV-03 / SEC-09: documents a moderator asked for, in the private bucket,
-- deleted 30 days after the review decision.
CREATE TABLE moderation.documents (
    id           uuid PRIMARY KEY,
    listing_id   uuid NOT NULL REFERENCES listing.listings (id) ON DELETE CASCADE,
    user_id      uuid NOT NULL,
    object_key   text NOT NULL,
    content_type text NOT NULL,
    bytes        int NOT NULL CHECK (bytes > 0),
    created_at   timestamptz NOT NULL,
    uploaded_at  timestamptz,
    decided_at   timestamptz
);
CREATE INDEX documents_listing ON moderation.documents (listing_id, created_at);
CREATE INDEX documents_purge ON moderation.documents (decided_at) WHERE decided_at IS NOT NULL;

-- +goose Down
DROP TABLE moderation.documents;
DROP TABLE catalog.place_request_listings;
DROP TABLE catalog.place_requests;
DROP INDEX listing.listings_pincode;
