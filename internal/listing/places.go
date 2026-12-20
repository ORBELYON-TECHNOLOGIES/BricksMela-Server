package listing

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/platform/ids"
)

// NearbyKinds are the places a publisher may pick as a nearby place:
// localities, landmarks and India Post areas (LIST-10). Cities, districts and
// bare PIN codes are too large to be "nearby".
var NearbyKinds = []string{"locality", "landmark", "area"}

// settleNearby checks each nearby place against the BricksMela place list:
// a picked place takes the list's spelling; an ID that is unknown or of the
// wrong kind makes the place a typed one. It returns the typed places.
func (s *Service) settleNearby(c *domain.Content) []domain.NearbyPlace {
	var typed []domain.NearbyPlace
	dict := s.loc.Dict()
	for i := range c.Nearby {
		n := &c.Nearby[i]
		if n.PlaceID != "" {
			if p, ok := dict.Lookup(n.PlaceID); ok && domain.In(p.Kind, NearbyKinds) {
				n.Name = p.Name
				continue
			}
			n.PlaceID = ""
		}
		typed = append(typed, *n)
	}
	return typed
}

// queueTypedPlaces records typed nearby places for staff curation (LIST-10):
// one request per name and PIN code, each listing counted once.
func (s *Service) queueTypedPlaces(ctx context.Context, tx pgx.Tx, l *Listing, c *domain.Content, typed []domain.NearbyPlace) error {
	now := s.d.Now()
	for _, n := range typed {
		key := strings.ToLower(n.Name)
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO catalog.place_requests (id, name, name_key, pincode, city, category, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $7)
			ON CONFLICT (name_key, pincode) DO UPDATE SET updated_at = excluded.updated_at
			RETURNING id::text`, ids.New(), n.Name, key, c.Address.Pincode, c.Address.City, n.Category, now).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO catalog.place_request_listings (request_id, listing_id) VALUES ($1, $2)
			ON CONFLICT DO NOTHING`, id, l.ID); err != nil {
			return err
		}
	}
	return nil
}
