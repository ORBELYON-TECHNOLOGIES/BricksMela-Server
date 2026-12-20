-- A search with no city, area or PIN code is scoped to a state or union
-- territory (the search area picker): each search row records its state's
-- place ID, and a state search reads only that state's rows by index.

-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE search.listing_search ADD COLUMN IF NOT EXISTS state_id text NOT NULL DEFAULT '';
-- Existing rows: the same ID catalog.StateID gives (normalised name, older
-- names mapped); listings written from now on are set by the projector.
UPDATE search.listing_search s SET state_id = 'state:' || CASE n
        WHEN 'orissa' THEN 'odisha'
        WHEN 'pondicherry' THEN 'puducherry'
        WHEN 'uttaranchal' THEN 'uttarakhand'
        WHEN 'chattisgarh' THEN 'chhattisgarh'
        WHEN 'nct-of-delhi' THEN 'delhi'
        WHEN 'jammu-kashmir' THEN 'jammu-and-kashmir'
        WHEN 'andaman-and-nicobar' THEN 'andaman-and-nicobar-islands'
        WHEN 'andaman-nicobar' THEN 'andaman-and-nicobar-islands'
        WHEN 'the-dadra-and-nagar-haveli-and-daman-and-diu' THEN 'dadra-and-nagar-haveli-and-daman-and-diu'
        WHEN 'dadra-and-nagar-haveli' THEN 'dadra-and-nagar-haveli-and-daman-and-diu'
        WHEN 'daman-and-diu' THEN 'dadra-and-nagar-haveli-and-daman-and-diu'
        ELSE n END
    FROM (SELECT id, trim(BOTH '-' FROM regexp_replace(lower(state), '[^[:alnum:]]+', '-', 'g')) AS n
          FROM listing.listings WHERE state <> '') l
    WHERE l.id = s.listing_id AND s.state_id = '';
-- A state search ranked from the index alone, like ls_city_rank for a city
-- (every column Best Match and the rent filter read), and newest first,
-- like ls_city_published.
CREATE INDEX CONCURRENTLY IF NOT EXISTS ls_state_rank ON search.listing_search (state_id, category, rent_paise)
    INCLUDE (listing_id, duplicate_group, location, city_dist_m, fresh_at, quality_score, not_confirmed, rent_low, rent_high,
        option_rents);
CREATE INDEX CONCURRENTLY IF NOT EXISTS ls_state_published ON search.listing_search (state_id, published_at DESC, listing_id);

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS search.ls_state_published;
DROP INDEX CONCURRENTLY IF EXISTS search.ls_state_rank;
ALTER TABLE search.listing_search DROP COLUMN IF EXISTS state_id;
