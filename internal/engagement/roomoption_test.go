package engagement

import (
	"testing"

	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/platform/apperr"
)

// A Tag may name a PG / hostel room option (TAG-01, LIST-11): a known option
// is named by its sharing type; an unknown one is refused; none is fine.
func TestRoomOptionLabel(t *testing.T) {
	double, triple := "double", "triple"
	l := &listing.Listing{Content: domain.Content{RoomOptions: []domain.RoomOption{
		{ID: "a", Sharing: &double}, {ID: "b", Sharing: &triple}, {ID: "c"}}}}
	if got, err := roomOptionLabel(l, nil); got != nil || err != nil {
		t.Fatalf("no option: %v %v", got, err)
	}
	got, err := roomOptionLabel(l, &[]string{"b"}[0])
	if err != nil || got == nil || *got != domain.SharingLabel("triple") {
		t.Fatalf("option b: %v %v", got, err)
	}
	if got, err := roomOptionLabel(l, &[]string{"c"}[0]); got != nil || err != nil {
		t.Fatalf("an option with no sharing type: %v %v", got, err)
	}
	if _, err := roomOptionLabel(l, &[]string{"zz"}[0]); apperr.As(err) == nil || apperr.As(err).Code != apperr.Validation {
		t.Fatalf("an unknown option: %v", err)
	}
}
