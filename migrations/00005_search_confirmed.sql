-- Best Match freshness (section 21.4 D: "newer and recently confirmed
-- listings score higher"): when the publisher last confirmed the listing is
-- still available, beside its last meaningful update.

-- +goose Up
ALTER TABLE search.listing_search ADD COLUMN confirmed_at timestamptz;
UPDATE search.listing_search s SET confirmed_at = l.last_confirmed_at
FROM listing.listings l WHERE l.id = s.listing_id;

-- +goose Down
ALTER TABLE search.listing_search DROP COLUMN confirmed_at;
