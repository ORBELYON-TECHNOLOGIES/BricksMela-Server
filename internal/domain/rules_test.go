package domain

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

// complete is a flat listing that satisfies the required set.
func complete(now time.Time) *Content {
	return &Content{
		Category:   ptr("flat"),
		Name:       "Lake View Residency",
		Address:    Address{FullAddress: "12 Lake Road", Pincode: "700091", Locality: "Salt Lake", City: "Kolkata"},
		Keyword:    "Salt Lake",
		Aliases:    []string{"Bidhannagar"},
		Photos:     []Photo{{ID: "p1", Label: "mainRoom"}},
		Specs:      Specs{BHK: ptr("bhk2")},
		Furnishing: ptr("furnished"),
		Rent: Rent{RentPaise: ptr[int64](15_000_00), DepositPaise: ptr[int64](30_000_00),
			ElectricityIncluded: ptr(false)},
		Rules: Rules{WhoCanStay: []string{"family"}},
		Gate:  Gate{Access24h: ptr(true)},
		Terms: Terms{AvailableFrom: ptr(now)},
	}
}

func TestValidateCompleteListing(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	if issues := Validate(complete(now), "owner", now, 10); len(issues) != 0 {
		t.Fatalf("complete listing has issues: %v", issues)
	}
}

func TestValidateBoundaries(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		role  string
		edit  func(c *Content)
		issue Issue
	}{
		{"rent below 500", "owner", func(c *Content) { c.Rent.RentPaise = ptr[int64](499_99) }, "rentOutOfRange"},
		{"rent above 10 lakh", "owner", func(c *Content) { c.Rent.RentPaise = ptr[int64](1_000_000_01) }, "rentOutOfRange"},
		{"deposit above 24x", "owner", func(c *Content) { c.Rent.DepositPaise = ptr[int64](15_000_00*24 + 1) }, "depositOutOfRange"},
		{"tenant posting a flat", "tenant", func(c *Content) {}, "categoryNotAllowed"},
		{"broker without disclosure", "broker", func(c *Content) {}, "brokerageMissing"},
		{"six aliases", "owner", func(c *Content) { c.Aliases = []string{"a", "b", "c", "d", "e", "f"} }, "tooManyAliases"},
		{"alias over 40", "owner", func(c *Content) { c.Aliases = []string{strings.Repeat("x", 41)} }, "aliasTooLong"},
		{"name over 80", "owner", func(c *Content) { c.Name = strings.Repeat("n", 81) }, "nameTooLong"},
		{"bad PIN", "owner", func(c *Content) { c.Address.Pincode = "012345" }, "pincodeInvalid"},
		{"no photos", "owner", func(c *Content) { c.Photos = nil }, "photoMissing"},
		{"11 photos", "owner", func(c *Content) {
			c.Photos = nil
			for i := range 11 {
				c.Photos = append(c.Photos, Photo{ID: string(rune('a' + i)), Label: "mainRoom"})
			}
		}, "tooManyPhotos"},
		{"gate no without times", "owner", func(c *Content) { c.Gate = Gate{Access24h: ptr(false), OpensAtMinutes: ptr(360)} }, "gateMissing"},
		{"available in 91 days", "owner", func(c *Content) { c.Terms.AvailableFrom = ptr(now.AddDate(0, 0, 91)) }, "availableFromOutOfRange"},
		{"available yesterday", "owner", func(c *Content) { c.Terms.AvailableFrom = ptr(now.AddDate(0, 0, -1)) }, "availableFromOutOfRange"},
		{"12 month agreement", "owner", func(c *Content) { c.Terms.AgreementMonths = ptr(12) }, "agreementTooLong"},
		{"pg without options", "owner", func(c *Content) { c.Category = ptr("pg") }, "roomOptionMissing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := complete(now)
			tc.edit(c)
			if issues := Validate(c, tc.role, now, 10); !slices.Contains(issues, tc.issue) {
				t.Fatalf("want %s, got %v", tc.issue, issues)
			}
		})
	}
	// The exact limits are accepted.
	c := complete(now)
	c.Rent.RentPaise = ptr[int64](RentMinPaise)
	c.Rent.DepositPaise = ptr[int64](RentMinPaise * 24)
	c.Terms.AvailableFrom = ptr(now.AddDate(0, 0, 90))
	c.Terms.AgreementMonths = ptr(11)
	c.Aliases = []string{"a", "b", "c", "d", strings.Repeat("y", 40)}
	if issues := Validate(c, "owner", now, 10); len(issues) != 0 {
		t.Fatalf("limits must be accepted: %v", issues)
	}
}

func TestSanitizeScrubsAndDropsUnknown(t *testing.T) {
	c := &Content{
		Category:    ptr("castle"),
		Description: "Call 98765 43210 or mail me@x.com, see www.spam.in now",
		Amenities:   []string{"wifi", "wifi", "<script>", "lift"},
		Photos:      []Photo{{ID: "a", Label: "mainRoom", IsCover: true}, {ID: "a", Label: "kitchen"}, {ID: "b", Label: "nope"}, {ID: "c", Label: "kitchen", IsCover: true}},
		RoomOptions: []RoomOption{{ID: "x", AvailableBeds: -4}},
		Rent:        Rent{RentPaise: ptr[int64](-1)},
	}
	Sanitize(c, 10)
	if c.Category != nil {
		t.Fatal("unknown category must be dropped")
	}
	if strings.ContainsAny(c.Description, "@0123456789") || strings.Contains(c.Description, "www") {
		t.Fatalf("contact left in description: %q", c.Description)
	}
	if !slices.Equal(c.Amenities, []string{"wifi", "lift"}) {
		t.Fatalf("amenities: %v", c.Amenities)
	}
	if len(c.Photos) != 2 || c.Photos[1].IsCover {
		t.Fatalf("photos: %+v", c.Photos)
	}
	if c.RoomOptions != nil {
		t.Fatal("room options only for PG / hostel")
	}
	if c.Rent.RentPaise != nil {
		t.Fatal("negative money must be dropped")
	}
}

func TestMoveInNoDoubleCounting(t *testing.T) {
	c := complete(time.Now())
	c.Rent.AdvanceRentMonths = ptr(2)
	c.Rent.FirstMonthAtMoveIn = ptr(true)
	c.Rent.OneTimeChargesPaise = ptr[int64](0)
	m := ComputeMoveIn(c, "owner", nil)
	if m.Items["advanceRent"] != 30_000_00 || m.Items["firstMonthRent"] != 0 || m.Total() != 60_000_00 {
		t.Fatalf("move-in: %+v total %d", m, m.Total())
	}
	c.Rent.AdvanceRentMonths = ptr(0)
	m = ComputeMoveIn(c, "broker", nil)
	if m.Items["firstMonthRent"] != 15_000_00 || !slices.Contains(m.NotStated, "brokerage") {
		t.Fatalf("move-in broker: %+v", m)
	}
}

func TestPGDisplayRentIsLowestFreeBed(t *testing.T) {
	c := &Content{Category: ptr("pg"), RoomOptions: []RoomOption{
		{ID: "a", Sharing: ptr("single"), RentPaise: ptr[int64](9000_00), DepositPaise: ptr[int64](0), AvailableBeds: 0},
		{ID: "b", Sharing: ptr("twoSharing"), RentPaise: ptr[int64](7000_00), DepositPaise: ptr[int64](0), AvailableBeds: 2},
		{ID: "c", Sharing: ptr("threeSharing"), RentPaise: ptr[int64](6000_00), DepositPaise: ptr[int64](0), AvailableBeds: 0},
	}}
	if r := c.DisplayRentPaise(); r == nil || *r != 7000_00 {
		t.Fatalf("display rent: %v", r)
	}
}

func TestTransitions(t *testing.T) {
	allowed := [][2]string{{Draft, PendingReview}, {PendingReview, Live}, {Live, PausedByPublisher},
		{PausedByPublisher, Live}, {Rented, Live}, {Live, LiveNotConfirmed}, {LiveNotConfirmed, PausedNotConfirmed},
		{Rejected, Deleted}, {Suspended, Rejected}}
	refused := [][2]string{{Draft, Live}, {Rejected, Live}, {Deleted, Draft}, {Draft, Suspended},
		{PausedByPublisher, Rented}, {Live, Live}, {Suspended, PausedPlanExpired}}
	for _, p := range allowed {
		if !Allowed(p[0], p[1]) {
			t.Errorf("%s -> %s must be allowed", p[0], p[1])
		}
	}
	for _, p := range refused {
		if Allowed(p[0], p[1]) {
			t.Errorf("%s -> %s must be refused", p[0], p[1])
		}
	}
}

func TestStrength(t *testing.T) {
	c := complete(time.Now())
	if s := Strength(c); s < 8 || s > 100 {
		t.Fatalf("strength %d", s)
	}
	for i := range 6 {
		c.Photos = append(c.Photos, Photo{ID: string(rune('k' + i))})
	}
	base := Strength(c)
	c.Description = "Bright home"
	if Strength(c) <= base {
		t.Fatal("filling an optional field must raise strength")
	}
}

// An exact location (BR-29) is kept only for a real point in India; anything
// else is dropped, so the listing shows 'Approximate location'.
func TestGPSOnlyInsideIndia(t *testing.T) {
	for _, c := range []struct {
		name string
		gps  GPS
		keep bool
	}{
		{"Salt Lake, Kolkata", GPS{Lat: 22.5867, Lng: 88.4106}, true},
		{"Kanyakumari", GPS{Lat: 8.0883, Lng: 77.5385}, true},
		{"London", GPS{Lat: 51.5072, Lng: -0.1276}, false},
		{"zero point", GPS{}, false},
		{"latitude out of range", GPS{Lat: 120, Lng: 80}, false},
		{"longitude past India", GPS{Lat: 20, Lng: 120}, false},
	} {
		content := &Content{Address: Address{GPS: &c.gps}}
		Sanitize(content, 10)
		if (content.Address.GPS != nil) != c.keep || content.Address.HasExactGPS != c.keep {
			t.Errorf("%s: kept %v, exact %v, want %v", c.name, content.Address.GPS != nil, content.Address.HasExactGPS, c.keep)
		}
	}
	nan := &Content{Address: Address{GPS: &GPS{Lat: math.NaN(), Lng: 80}}}
	Sanitize(nan, 10)
	if nan.Address.GPS != nil {
		t.Error("a NaN point was kept")
	}
}
