-- Search speed (section 21.4, 22): values every search used to compute per
-- row are stored once per listing. Results are unchanged.

-- +goose Up

-- +goose StatementBegin
CREATE FUNCTION search.arr_min(bigint[]) RETURNS bigint LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS 'SELECT min(x) FROM unnest($1) x';
-- +goose StatementEnd
-- +goose StatementBegin
CREATE FUNCTION search.arr_max(bigint[]) RETURNS bigint LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS 'SELECT max(x) FROM unnest($1) x';
-- +goose StatementEnd

-- The lowest and highest rent of a listing and its PG / hostel options with
-- free beds: a rent range can only match when it overlaps them, so the
-- per-option check runs only for those listings.
ALTER TABLE search.listing_search
    ADD COLUMN rent_low bigint GENERATED ALWAYS AS (least(rent_paise, search.arr_min(option_rents))) STORED,
    ADD COLUMN rent_high bigint GENERATED ALWAYS AS (greatest(rent_paise, search.arr_max(option_rents))) STORED,
    -- Best Match's listing quality part (strength and a rating of 3+ reviews).
    ADD COLUMN quality_score float8 GENERATED ALWAYS AS (strength_pct::float8 / 100 * 0.7 +
        CASE WHEN rating_count >= 3 THEN rating_avg::float8 / 5 ELSE 0 END * 0.3) STORED,
    -- Best Match freshness counts from the latest update or confirmation.
    ADD COLUMN fresh_at timestamptz GENERATED ALWAYS AS (greatest(updated_at, confirmed_at)) STORED;

-- +goose Down
ALTER TABLE search.listing_search DROP COLUMN fresh_at, DROP COLUMN quality_score, DROP COLUMN rent_high, DROP COLUMN rent_low;
DROP FUNCTION search.arr_max(bigint[]);
DROP FUNCTION search.arr_min(bigint[]);
