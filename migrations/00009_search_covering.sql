-- Search speed (section 22): a whole-city search ranks every Live listing of
-- the city.
--
-- 1. Each search row also holds the card and keywords, so the rows sit one
--    per page and ranking 5,000 listings read 5,000 pages. ls_city_rank holds
--    every column the ranking reads (Best Match and the rent filter), so the
--    database ranks from the index alone. It replaces ls_city_category_rent
--    with the same key, so every query that used that index can use this one.
-- 2. A whole-city search measures distance from the city's centre, which is
--    fixed per listing: city_dist_m stores it when the listing is written
--    (search falls back to computing it when it is missing). City centres are
--    set once and never moved (catalog curation keeps the first one).
--
-- Indexes are built CONCURRENTLY: search keeps running during the change.

-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE search.listing_search ADD COLUMN IF NOT EXISTS city_dist_m float8;
UPDATE search.listing_search s SET city_dist_m = ST_Distance(s.location, c.centre, false)
    FROM catalog.cities c WHERE c.id = s.city_id AND c.centre IS NOT NULL;
CREATE INDEX CONCURRENTLY IF NOT EXISTS ls_city_rank ON search.listing_search (city_id, category, rent_paise)
    INCLUDE (listing_id, duplicate_group, location, city_dist_m, fresh_at, quality_score, not_confirmed, rent_low, rent_high,
        option_rents);
DROP INDEX CONCURRENTLY IF EXISTS search.ls_city_category_rent;

-- +goose Down
CREATE INDEX CONCURRENTLY IF NOT EXISTS ls_city_category_rent ON search.listing_search (city_id, category, rent_paise);
DROP INDEX CONCURRENTLY IF EXISTS search.ls_city_rank;
ALTER TABLE search.listing_search DROP COLUMN IF EXISTS city_dist_m;
