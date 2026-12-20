-- +goose Up

-- MOD-03: a listing waiting past the red mark alerts the Super Admins once.
ALTER TABLE moderation.queue ADD COLUMN red_alerted_at timestamptz;

-- PRIV-06 and PRIV-04: the daily purge finds old leads and reveals by time.
CREATE INDEX leads_created ON engagement.leads (created_at);
CREATE INDEX number_reveals_at ON engagement.number_reveals (revealed_at);
CREATE INDEX daily_viewers_day ON analytics.daily_viewers (day);
-- SUP-01: resolved tickets close 7 days after they were resolved.
CREATE INDEX tickets_resolved ON support.tickets (resolved_at) WHERE status = 'resolved';
-- PRIV-10: deleted listings are emptied 30 days after deletion.
CREATE INDEX listings_deleted ON listing.listings (deleted_at) WHERE status = 'deleted';

-- +goose Down
DROP INDEX listing.listings_deleted;
DROP INDEX support.tickets_resolved;
DROP INDEX analytics.daily_viewers_day;
DROP INDEX engagement.number_reveals_at;
DROP INDEX engagement.leads_created;
ALTER TABLE moderation.queue DROP COLUMN red_alerted_at;
