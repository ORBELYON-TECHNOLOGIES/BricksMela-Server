package moderation

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/search"
)

// Duplicate is another listing that may be the same property (MOD-04).
type Duplicate struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Status        string `json:"status"`
	PublisherRole string `json:"publisherRole"`
	SamePublisher bool   `json:"samePublisher"`
	// Reasons: address (same normalised address and PIN code), location
	// (within 30 m, same category and BHK), photo (same perceptual hash),
	// name (nearly the same name, same PIN code and category).
	Reasons []string `json:"reasons"`
	// Confirmed: already confirmed as the same property (BR-34).
	Confirmed bool `json:"confirmed"`
}

// nearbyMetres is how close two listings must be to be the same building.
const nearbyMetres = 30

// photoBits: two photos whose 64-bit perceptual hashes differ in at most
// this many bits are treated as the same photo.
const photoBits = 6

// Duplicates finds listings that may be the same property as l: by
// normalised address, coordinates with the same attributes, photo hash and
// name (section 6.5, MOD-04). Deleted, rejected and draft listings are left out.
func (s *Service) Duplicates(ctx context.Context, q db.Querier, listingID string) ([]Duplicate, error) {
	rows, err := q.Query(ctx, `WITH me AS (
			SELECT id, publisher_id, pincode, location, category, duplicate_group, lower(name) AS lname,
				regexp_replace(lower(content->'address'->>'fullAddress'), '[^a-z0-9]', '', 'g') AS addr, content->'specs'->>'bhk' AS bhk
			FROM listing.listings WHERE id = $1),
		cand AS (
			SELECT o.id, 'address' AS reason FROM listing.listings o, me
				WHERE o.pincode = me.pincode AND o.id <> me.id AND me.addr <> ''
					AND regexp_replace(lower(o.content->'address'->>'fullAddress'), '[^a-z0-9]', '', 'g') = me.addr
			UNION ALL
			SELECT o.id, 'location' FROM listing.listings o, me
				WHERE o.pincode = me.pincode AND o.id <> me.id AND me.location IS NOT NULL
					AND ST_DWithin(o.location, me.location, $2) AND o.category IS NOT DISTINCT FROM me.category
					AND (o.content->'specs'->>'bhk') IS NOT DISTINCT FROM me.bhk
			UNION ALL
			SELECT b.listing_id, 'photo' FROM media.photos a JOIN media.photos b ON a.phash = b.phash AND b.listing_id <> a.listing_id
				WHERE a.listing_id = $1 AND a.phash IS NOT NULL
			UNION ALL
			-- Nearly the same photo (re-saved, resized, lightly cropped): the
			-- perceptual hashes differ in a few bits. Compared within the PIN code.
			SELECT b.listing_id, 'photo' FROM media.photos a CROSS JOIN me
				JOIN listing.listings o ON o.pincode = me.pincode AND o.id <> me.id
				JOIN media.photos b ON b.listing_id = o.id AND b.phash IS NOT NULL
				WHERE a.listing_id = $1 AND a.phash IS NOT NULL AND bit_count((a.phash # b.phash)::bit(64)) <= $3
			UNION ALL
			SELECT o.id, 'name' FROM listing.listings o, me
				WHERE o.pincode = me.pincode AND o.id <> me.id AND length(me.lname) >= 6
					AND o.category IS NOT DISTINCT FROM me.category AND similarity(lower(o.name), me.lname) >= 0.8)
		SELECT o.id::text, o.name, o.status, o.publisher_role, o.publisher_id = me.publisher_id,
			array_agg(DISTINCT c.reason ORDER BY c.reason), coalesce(o.duplicate_group = me.duplicate_group, false)
		FROM cand c JOIN listing.listings o ON o.id = c.id CROSS JOIN me
		WHERE o.status NOT IN ('deleted', 'rejected', 'draft')
		GROUP BY o.id, o.name, o.status, o.publisher_role, o.publisher_id, me.publisher_id, o.duplicate_group, me.duplicate_group
		ORDER BY count(DISTINCT c.reason) DESC, o.id LIMIT 10`, listingID, nearbyMetres, photoBits)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Duplicate{}
	for rows.Next() {
		var d Duplicate
		if err := rows.Scan(&d.ID, &d.Name, &d.Status, &d.PublisherRole, &d.SamePublisher, &d.Reasons, &d.Confirmed); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// duplicateFlags turns unconfirmed duplicates into check flags; a duplicate a
// moderator already confirmed holds nothing again.
func duplicateFlags(list []Duplicate) []string {
	flag := map[string]string{"address": "duplicateAddress", "location": "duplicateLocation", "photo": "duplicatePhotos",
		"name": "duplicateName"}
	var out []string
	for _, d := range list {
		if d.Confirmed {
			continue
		}
		for _, r := range d.Reasons {
			out = append(out, flag[r])
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// ConfirmDuplicate records that two listings are the same property (BR-34):
// they join one duplicate group, so search shows one card and its details
// say "Also listed by". Nothing else changes: no listing, payment or history
// is lost, and Separate undoes it.
func (s *Service) ConfirmDuplicate(ctx context.Context, tx pgx.Tx, listingID, otherID string) error {
	if listingID == otherID || !ids.Valid(listingID) || !ids.Valid(otherID) {
		return apperr.Field("of", "Choose another listing.")
	}
	// Both rows locked in a fixed order, so two moderators never deadlock.
	first, second := min(listingID, otherID), max(listingID, otherID)
	a, err := s.listings.GetForUpdate(ctx, tx, first)
	if err != nil {
		return err
	}
	b, err := s.listings.GetForUpdate(ctx, tx, second)
	if err != nil {
		return err
	}
	for _, l := range []*listing.Listing{a, b} {
		if slices.Contains([]string{domain.Deleted, domain.Rejected, domain.Draft}, l.Status) {
			return apperr.Msg(apperr.Conflict, "Only listings under review or published can be confirmed as duplicates.")
		}
	}
	var group string
	switch {
	case a.DuplicateGroup != nil && b.DuplicateGroup != nil && *a.DuplicateGroup != *b.DuplicateGroup:
		// Two groups become one.
		group = *a.DuplicateGroup
		if _, err := tx.Exec(ctx, `UPDATE listing.listings SET duplicate_group = $1 WHERE duplicate_group = $2`, group, *b.DuplicateGroup); err != nil {
			return err
		}
	case a.DuplicateGroup != nil:
		group = *a.DuplicateGroup
	case b.DuplicateGroup != nil:
		group = *b.DuplicateGroup
	default:
		group = ids.New()
	}
	if _, err := tx.Exec(ctx, `UPDATE listing.listings SET duplicate_group = $1 WHERE id IN ($2, $3)`, group, a.ID, b.ID); err != nil {
		return err
	}
	return s.resyncGroup(ctx, tx, group, "")
}

// Separate takes a listing out of its duplicate group; a group left with one
// listing is dissolved.
func (s *Service) Separate(ctx context.Context, tx pgx.Tx, listingID string) error {
	l, err := s.listings.GetForUpdate(ctx, tx, listingID)
	if err != nil {
		return err
	}
	if l.DuplicateGroup == nil {
		return apperr.Msg(apperr.Conflict, "This listing is not marked as a duplicate.")
	}
	group := *l.DuplicateGroup
	if _, err := tx.Exec(ctx, `UPDATE listing.listings SET duplicate_group = NULL WHERE id = $1`, l.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE listing.listings SET duplicate_group = NULL WHERE duplicate_group = $1
		AND (SELECT count(*) FROM listing.listings WHERE duplicate_group = $1) < 2`, group); err != nil {
		return err
	}
	return s.resyncGroup(ctx, tx, group, l.ID)
}

// resyncGroup writes the group's listings (and one that just left it) to
// search, so cards and "Also listed by" change at once.
func (s *Service) resyncGroup(ctx context.Context, tx pgx.Tx, group, also string) error {
	rows, err := tx.Query(ctx, `SELECT id::text FROM listing.listings WHERE duplicate_group = $1 OR id = nullif($2, '')::uuid`, group, also)
	if err != nil {
		return err
	}
	var list []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		list = append(list, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	ch := &search.Changes{}
	for _, id := range list {
		l, err := s.listings.Get(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := s.listings.Sync(ctx, tx, ch, l); err != nil {
			return err
		}
	}
	// After the commit: bumped before it, a search in the gap would cache
	// the old rows under the new version.
	db.AfterCommit(tx, func() { ch.Publish(ctx, s.d.KV) })
	return nil
}
