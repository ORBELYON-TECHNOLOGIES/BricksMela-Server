-- Support ticket categories, editable without an app release (section 21:
-- content management - FAQ, word lists, reason codes, ticket categories).
-- Categories are never deleted, because tickets refer to them; an inactive
-- one is no longer offered. 'other' always stays active: emailed tickets
-- (SUP-02) use it.

-- +goose Up
CREATE TABLE content.ticket_categories (
    code     text PRIMARY KEY,
    label    text NOT NULL,
    position int NOT NULL DEFAULT 0,
    active   boolean NOT NULL DEFAULT true
);

-- The categories the apps offered until now, with the same labels.
INSERT INTO content.ticket_categories (code, label, position) VALUES
    ('account', 'Account', 0),
    ('payment', 'Payment / refund', 1),
    ('listing', 'Listing', 2),
    ('reportFollowUp', 'Report follow-up', 3),
    ('technical', 'Technical problem', 4),
    ('other', 'Other', 5);

-- +goose Down
DROP TABLE content.ticket_categories;
