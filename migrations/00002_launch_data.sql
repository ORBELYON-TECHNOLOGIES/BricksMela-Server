-- Launch values written in the SRS. Every one is editable by the Super Admin
-- afterwards; nothing here is sample or test data.

-- +goose Up

-- Plans and launch prices (section 4, BR-07 / BR-08): price 50 / 100, shown
-- 300 / 500, in paise, GST added on top.
INSERT INTO billing.plans (code, audience, days) VALUES
    ('publisher7', 'publisher', 7),
    ('publisher30', 'publisher', 30),
    ('tenant7', 'tenant', 7),
    ('tenant30', 'tenant', 30),
    ('boost7', 'boost', 7),
    ('boost30', 'boost', 30);

INSERT INTO billing.prices (plan_code, version, price_paise, shown_paise, valid_from) VALUES
    ('publisher7', 1, 5000, 30000, '2026-01-01T00:00:00Z'),
    ('publisher30', 1, 10000, 50000, '2026-01-01T00:00:00Z'),
    ('tenant7', 1, 5000, 30000, '2026-01-01T00:00:00Z'),
    ('tenant30', 1, 10000, 50000, '2026-01-01T00:00:00Z');
-- Boost prices are set by the Super Admin before Boost is switched on (section 4.7).
UPDATE billing.plans SET active = false WHERE audience = 'boost';

-- Property Listing Declaration, version 1 for each role (section 6.1).
-- Legal review of all three texts is required before launch.
INSERT INTO declaration.texts (role, version, common, role_specific, published_at)
SELECT r.role, 1, ARRAY[
    'The property details, address, photographs, rent, charges and other information are accurate and not misleading.',
    'The property is advertised for rent only (agreement up to 11 months); it is not for sale, not a builder or project promotion, and not incomplete or under construction.',
    'I have disclosed my capacity (owner, broker or tenant) and any brokerage or commission charged to the tenant or another party. BricksMela''s own fees are disclosed separately by BricksMela.',
    'I will not upload fraudulent, unauthorised, duplicate, prohibited or materially misleading listings, aliases or photos.',
    'BricksMela may request supporting documents, review, reject, suspend or remove the listing when there are reasonable compliance, fraud or policy concerns, under applicable law and the published terms.',
    'I accept responsibility for this declaration and agree to follow applicable laws and BricksMela''s terms and policies.'
], r.text, '2026-01-01T00:00:00Z'
FROM (VALUES
    ('owner', 'I am the legal owner of this property (or a co-owner with the consent of all co-owners) and have the right to rent it.'),
    ('broker', 'I have written authority from the owner to advertise this property for rent; I have disclosed my brokerage amount or method on the listing; I hold any registration or licence my state requires for brokers.'),
    ('tenant', 'I currently rent this place; my landlord permits me to share or sublet the room; I will not charge my roommate more than the share I have disclosed.')
) AS r(role, text);

-- Moderation reason codes (section 6.6).
INSERT INTO content.reason_codes (code, label, decision, position) VALUES
    ('unclearPhotos', 'Unclear photos', 'requestChanges', 1),
    ('wrongCategory', 'Wrong category', 'requestChanges', 2),
    ('wrongLocation', 'Wrong location', 'requestChanges', 3),
    ('missingDetails', 'Missing details', 'requestChanges', 4),
    ('contactInContent', 'Contact details in text or photos', 'requestChanges', 5),
    ('misleadingAlias', 'Misleading alias', 'requestChanges', 6),
    ('discriminatoryRule', 'Discriminatory rule', 'requestChanges', 7),
    ('saleOrRera', 'Sale or RERA-type property', 'reject', 10),
    ('fakeOrFraud', 'Fake or fraud', 'reject', 11),
    ('duplicateListing', 'Duplicate of another listing', 'reject', 12),
    ('prohibitedContent', 'Prohibited content', 'reject', 13),
    ('noRightToRent', 'Publisher has no right to rent', 'reject', 14),
    ('documentsNeeded', 'Supporting documents needed', 'askDocuments', 20),
    ('policyViolation', 'Policy violation', 'suspend', 30),
    ('repeatedFraud', 'Repeated fraud or abuse', 'banPublisher', 40);

-- Blocked phrases (section 6.5).
INSERT INTO content.word_lists (kind, phrase) VALUES
    ('blocked', 'for sale'),
    ('blocked', 'resale'),
    ('blocked', 'booking amount'),
    ('blocked', 'under construction'),
    ('blocked', 'pre-launch'),
    ('blocked', 'possession'),
    ('blocked', 'EMI'),
    ('blocked', 'investment'),
    ('blocked', 'lease 99 years');

-- Starter quick filter chips (section 21.4 G).
INSERT INTO search.quick_chips (id, label, filters, position) VALUES
    ('01936b2e-0000-7000-8000-000000000001', 'Under 10k', '{"rentMaxPaise": 1000000}', 1),
    ('01936b2e-0000-7000-8000-000000000002', '1 BHK', '{"bhk": ["bhk1"]}', 2),
    ('01936b2e-0000-7000-8000-000000000003', '2 BHK', '{"bhk": ["bhk2"]}', 3),
    ('01936b2e-0000-7000-8000-000000000004', 'PG for women', '{"category": "pg", "gender": "female"}', 4),
    ('01936b2e-0000-7000-8000-000000000005', 'PG for men', '{"category": "pg", "gender": "male"}', 5),
    ('01936b2e-0000-7000-8000-000000000006', 'Furnished', '{"furnishing": ["furnished"]}', 6),
    ('01936b2e-0000-7000-8000-000000000007', 'Owner only', '{"publishers": ["owner"]}', 7),
    ('01936b2e-0000-7000-8000-000000000008', 'Food included', '{"flags": ["foodIncluded"]}', 8);

-- Amenities and furnishing items (section 5.1). Codes that match search
-- filters use the filter's name.
INSERT INTO catalog.items (kind, code, label, position) VALUES
    ('amenity', 'ac', 'Air conditioning', 1),
    ('amenity', 'wifi', 'Wi-Fi', 2),
    ('amenity', 'lift', 'Lift', 3),
    ('amenity', 'powerBackup', 'Power backup', 4),
    ('amenity', 'bikeParking', 'Bike parking', 5),
    ('amenity', 'carParking', 'Car parking', 6),
    ('amenity', 'gasPipeline', 'Gas pipeline', 7),
    ('amenity', 'gated', 'Gated / security', 8),
    ('amenity', 'cctv', 'CCTV', 9),
    ('amenity', 'waterPurifier', 'Water purifier', 10),
    ('amenity', 'washingMachine', 'Washing machine', 11),
    ('amenity', 'geyser', 'Geyser', 12),
    ('amenity', 'housekeeping', 'Housekeeping', 13),
    ('amenity', 'laundry', 'Laundry', 14),
    ('amenity', 'gym', 'Gym', 15),
    ('furnishing', 'bed', 'Bed', 1),
    ('furnishing', 'wardrobe', 'Wardrobe', 2),
    ('furnishing', 'diningTable', 'Dining table', 3),
    ('furnishing', 'modularKitchen', 'Modular kitchen', 4),
    ('furnishing', 'sofa', 'Sofa', 5),
    ('furnishing', 'fridge', 'Fridge', 6),
    ('furnishing', 'tv', 'TV', 7),
    ('furnishing', 'curtains', 'Curtains', 8),
    ('furnishing', 'storage', 'Storage', 9),
    ('furnishing', 'studyTable', 'Study table', 10);

-- +goose Down
DELETE FROM catalog.items;
DELETE FROM search.quick_chips;
DELETE FROM content.word_lists;
DELETE FROM content.reason_codes;
DELETE FROM declaration.texts;
DELETE FROM billing.prices;
DELETE FROM billing.plans;
