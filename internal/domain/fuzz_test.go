package domain

import (
	"encoding/json"
	"testing"
	"time"
)

// FuzzListingContent: whatever JSON an app sends as a listing, cleaning it,
// checking it and scoring it never fail; cleaning is stable (cleaning twice
// is cleaning once); the strength stays 0 to 100; beds never go below 0.
func FuzzListingContent(f *testing.F) {
	f.Add([]byte(`{"category":"flat","name":"Lake View","rent":{"rentPaise":1800000,"depositPaise":3600000},"specs":{"bhk":"bhk2"}}`))
	f.Add([]byte(`{"category":"pg","roomOptions":[{"id":"a","rentPaise":500000,"availableBeds":-4},{"id":"b","availableBeds":2}]}`))
	f.Add([]byte(`{"photos":[{"id":"a","isCover":true},{"id":"a"}],"aliases":["x","x","y"],"nearby":[{"name":"","category":"metro","band":"km1to2"}]}`))
	f.Add([]byte(`{"address":{"gps":{"lat":91,"lng":-500}},"terms":{"agreementMonths":99,"availableFrom":"2099-01-01T00:00:00Z"}}`))
	f.Add([]byte(`{}`))
	now := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)
	f.Fuzz(func(t *testing.T, raw []byte) {
		var c Content
		if json.Unmarshal(raw, &c) != nil {
			return
		}
		Sanitize(&c, 10)
		once, _ := json.Marshal(c)
		Sanitize(&c, 10)
		twice, _ := json.Marshal(c)
		if string(once) != string(twice) {
			t.Fatalf("cleaning is not stable:\n%s\n%s", once, twice)
		}
		for _, role := range []string{"owner", "broker", "tenant"} {
			_ = Validate(&c, role, now, 10)
			_ = ComputeMoveIn(&c, role, nil)
		}
		if s := Strength(&c); s < 0 || s > 100 {
			t.Fatalf("strength %d", s)
		}
		for _, o := range c.RoomOptions {
			if o.AvailableBeds < 0 {
				t.Fatalf("negative beds left after cleaning: %d", o.AvailableBeds)
			}
		}
		_ = c.DisplayRentPaise()
		_ = c.Cover()
	})
}
