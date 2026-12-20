-- Closing SRS gaps: draft reminders (LIST-13), zero-result monitoring with
-- filters (SEARCH-17), scraping flags for staff (ACCESS-04) and report
-- decisions (REPORT-01).

-- +goose Up

-- A draft is deleted only after its owner was reminded, 7 days before.
ALTER TABLE listing.listings ADD COLUMN draft_reminded_at timestamptz;

-- Zero-result searches that had filters applied (no personal data).
ALTER TABLE search.place_stats ADD COLUMN zero_filtered int NOT NULL DEFAULT 0;

-- Scraping blocks, for staff to review. Devices and networks are stored only
-- as keyed hashes, never as raw identifiers or IP addresses.
CREATE TABLE admin.abuse_flags (
    subject  text PRIMARY KEY,
    kind     text NOT NULL CHECK (kind IN ('account', 'device', 'network')),
    user_id  uuid REFERENCES identity.users (id) ON DELETE CASCADE,
    endpoint text NOT NULL,
    blocks   int NOT NULL DEFAULT 1,
    first_at timestamptz NOT NULL,
    last_at  timestamptz NOT NULL
);
CREATE INDEX abuse_flags_recent ON admin.abuse_flags (last_at DESC);

-- The staff member who decided a report.
ALTER TABLE engagement.reports ADD COLUMN decided_by uuid;

-- +goose Down
ALTER TABLE engagement.reports DROP COLUMN decided_by;
DROP TABLE admin.abuse_flags;
ALTER TABLE search.place_stats DROP COLUMN zero_filtered;
ALTER TABLE listing.listings DROP COLUMN draft_reminded_at;
