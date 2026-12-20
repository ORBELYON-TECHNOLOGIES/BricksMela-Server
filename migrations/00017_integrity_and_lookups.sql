-- +goose Up

-- The other listings of a duplicate group are looked up on every details
-- view of a grouped listing (ENG-12). Without an index that read the whole
-- search table: measured at 1 lakh rows, 39.6 ms and 4,167 buffers before,
-- 0.04 ms and 3 buffers after. Only grouped listings are indexed (1 in 100
-- in the measurement: 48 kB beside a 33 MB table).
CREATE INDEX ls_duplicate_group ON search.listing_search (duplicate_group) WHERE duplicate_group IS NOT NULL;

-- The ledger is the money trail (BR-17, section 26): entries are added and
-- never changed or removed. The code only ever inserts; this makes the
-- database refuse anything else, whoever asks.
-- +goose StatementBegin
CREATE FUNCTION billing.refuse_ledger_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'billing.ledger is insert-only';
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER ledger_insert_only BEFORE UPDATE OR DELETE ON billing.ledger
    FOR EACH ROW EXECUTE FUNCTION billing.refuse_ledger_change();
CREATE TRIGGER ledger_no_truncate BEFORE TRUNCATE ON billing.ledger
    FOR EACH STATEMENT EXECUTE FUNCTION billing.refuse_ledger_change();

-- +goose Down
DROP TRIGGER ledger_no_truncate ON billing.ledger;
DROP TRIGGER ledger_insert_only ON billing.ledger;
DROP FUNCTION billing.refuse_ledger_change();
DROP INDEX search.ls_duplicate_group;
