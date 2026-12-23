// Package domain holds the listing model and its rules, shared by the
// listing, search, engagement and moderation modules. JSON names match the
// app's codec exactly (bm_api codec.dart): camelCase, enum names, paise,
// ISO-8601 UTC.
package domain

import (
	"slices"
	"time"
)

// Enum value sets (bm_api enums.dart).
var (
	Roles             = []string{"owner", "broker", "tenant"}
	Categories        = []string{"house", "villa", "flat", "pg", "hostel", "roommate"}
	BHKTypes          = []string{"rk1", "bhk1", "bhk2", "bhk3", "bhk4", "bhk5", "privateRoom", "sharedRoom"}
	SharingTypes      = []string{"single", "twoSharing", "threeSharing", "fourPlus"}
	Furnishings       = []string{"furnished", "semiFurnished", "unfurnished"}
	FoodAvailability  = []string{"included", "extraCost", "notAvailable"}
	MealTypes         = []string{"breakfast", "lunch", "dinner"}
	DietTypes         = []string{"veg", "nonVeg", "both"}
	TenantPreferences = []string{"family", "bachelorMen", "bachelorWomen", "students", "workingProfessionals", "couples"}
	Genders           = []string{"male", "female", "any"}
	NearbyCategories  = []string{"metro", "railway", "busStop", "landmark", "market", "hospital", "school", "office", "other"}
	DistanceBands     = []string{"under500m", "km05to1", "km1to2", "km2to5", "km5plus"}
	PhotoLabels       = []string{"mainRoom", "livingRoom", "diningRoom", "bedroom1", "bedroom2", "bedroom3", "bedroom4",
		"bedroom5", "kitchen", "washroom", "balcony", "exterior", "entrance", "parking", "commonArea", "amenities"}
	FilterFlags = []string{"foodIncluded", "foodAvailable", "rating4Plus", "recentlyConfirmed", "electricityIncluded",
		"maintenanceIncluded", "noBrokerage", "couplesAllowed", "visitorsAllowed", "petsAllowed", "nonVegAllowed",
		"smokingAllowed", "access24h", "ownerNotOnPremises", "attachedWashroom", "bikeParking", "carParking", "lift",
		"powerBackup", "gasPipeline", "wifi", "gated", "ac", "nearMetro", "nearRailway", "nearBusStop"}
	Sorts = []string{"bestMatch", "nearest", "farthest", "rentLowToHigh", "rentHighToLow", "newest", "oldest",
		"recentlyUpdated", "depositLow", "depositHigh", "rentPerSqftLow", "rentPerSqftHigh", "areaLargest",
		"areaSmallest", "availableSoonest", "highestRated", "mostReviewed", "mostComplete"}
)

// In reports whether v is one of set.
func In(v string, set []string) bool { return slices.Contains(set, v) }

// Listing statuses (section 5.7).
const (
	Draft              = "draft"
	PendingReview      = "pendingReview"
	ChangesRequested   = "changesRequested"
	Live               = "live"
	LiveNotConfirmed   = "liveNotConfirmed"
	PausedNotConfirmed = "pausedNotConfirmed"
	PausedPlanExpired  = "pausedPlanExpired"
	PausedByPublisher  = "pausedByPublisher"
	Full               = "full"
	Rented             = "rented"
	Suspended          = "suspended"
	Rejected           = "rejected"
	Deleted            = "deleted"
)

// InSearch reports a status that is shown in search (Live, or Live but not
// confirmed recently).
func InSearch(status string) bool { return status == Live || status == LiveNotConfirmed }

// HasRoomOptions reports whether the category is a PG or a hostel, which is
// one listing with room options (BR-02).
func HasRoomOptions(category string) bool { return category == "pg" || category == "hostel" }

// SharedHousing reports whether the food and gender questions apply.
func SharedHousing(category string) bool { return HasRoomOptions(category) || category == "roommate" }

// GPS is a position in decimal degrees.
type GPS struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// Address is where the property is, as the publisher gave it.
type Address struct {
	FullAddress     string `json:"fullAddress"`
	Pincode         string `json:"pincode"`
	Locality        string `json:"locality"`
	City            string `json:"city"`
	District        string `json:"district"`
	State           string `json:"state"`
	Street          string `json:"street"`
	Landmark        string `json:"landmark"`
	FloorLabel      string `json:"floorLabel"`
	Directions      string `json:"directions"`
	HasExactGPS     bool   `json:"hasExactGps"`
	ShowFullAddress bool   `json:"showFullAddress"`
	GPS             *GPS   `json:"gps,omitempty"`
}

// NearbyPlace is a place near the property and its distance band (one of
// DistanceBands).
type NearbyPlace struct {
	Name     string `json:"name"`
	Category string `json:"category"`
	Band     string `json:"band"`
	// PlaceID is set when the place was picked from the BricksMela place
	// list; a typed place has none and is queued for staff (LIST-10).
	PlaceID string `json:"placeId,omitempty"`
}

// Photo is one photo of a listing.
type Photo struct {
	ID           string  `json:"id"`
	Label        string  `json:"label"`
	RoomOptionID *string `json:"roomOptionId"`
	IsCover      bool    `json:"isCover"`
	// Filled by the server when the listing is shown.
	URL      *string `json:"url,omitempty"`
	ThumbURL *string `json:"thumbUrl,omitempty"` // 400 px thumbnail
	BlurHash *string `json:"blurHash,omitempty"`
	Bytes    int     `json:"bytes,omitempty"`
}

// Specs are the property's layout and measurements.
type Specs struct {
	BHK              *string `json:"bhk"`
	LivingRooms      *int    `json:"livingRooms"`
	Washrooms        *int    `json:"washrooms"`
	AreaSqft         *int    `json:"areaSqft"`
	Floor            *int    `json:"floor"`
	TotalFloors      *int    `json:"totalFloors"`
	PropertyAgeYears *int    `json:"propertyAgeYears"`
	Capacity         *int    `json:"capacity"`
	Facing           string  `json:"facing"`
}

// RoomOption is one kind of room in a PG or hostel, with its own rent and
// deposit (BR-02).
type RoomOption struct {
	ID               string  `json:"id"`
	Sharing          *string `json:"sharing"`
	RentPaise        *int64  `json:"rentPaise"`
	DepositPaise     *int64  `json:"depositPaise"`
	AvailableBeds    int     `json:"availableBeds"`
	AttachedWashroom bool    `json:"attachedWashroom"`
	AC               bool    `json:"ac"`
	Balcony          bool    `json:"balcony"`
	StudyTable       bool    `json:"studyTable"`
}

// Complete reports whether sharing type, rent and deposit are all set.
func (o RoomOption) Complete() bool {
	return o.Sharing != nil && o.RentPaise != nil && o.DepositPaise != nil
}

// Food is whether meals are offered, which ones, and what they cost extra.
type Food struct {
	Availability   *string  `json:"availability"`
	Meals          []string `json:"meals"`
	Diet           *string  `json:"diet"`
	ExtraCostPaise *int64   `json:"extraCostPaise"`
}

// Rent is the monthly rent and every other charge the tenant pays.
type Rent struct {
	RentPaise           *int64 `json:"rentPaise"`
	DepositPaise        *int64 `json:"depositPaise"`
	DepositTerms        string `json:"depositTerms"`
	AdvanceRentMonths   *int   `json:"advanceRentMonths"`
	FirstMonthAtMoveIn  *bool  `json:"firstMonthAtMoveIn"`
	MaintenanceIncluded *bool  `json:"maintenanceIncluded"`
	MaintenancePaise    *int64 `json:"maintenancePaise"`
	ElectricityIncluded *bool  `json:"electricityIncluded"`
	ElectricityNote     string `json:"electricityNote"`
	WaterNote           string `json:"waterNote"`
	OneTimeChargesPaise *int64 `json:"oneTimeChargesPaise"`
	Negotiable          *bool  `json:"negotiable"`
	BrokeragePaise      *int64 `json:"brokeragePaise"`
	BrokerageNote       string `json:"brokerageNote"`
}

// Rules are the house rules: who may stay and what is allowed.
type Rules struct {
	WhoCanStay       []string `json:"whoCanStay"`
	Gender           *string  `json:"gender"`
	UnmarriedCouples *bool    `json:"unmarriedCouples"`
	Visitors         *bool    `json:"visitors"`
	OvernightGuests  *bool    `json:"overnightGuests"`
	Smoking          *bool    `json:"smoking"`
	Alcohol          *bool    `json:"alcohol"`
	Pets             *bool    `json:"pets"`
	NonVegCooking    *bool    `json:"nonVegCooking"`
	OwnerOnPremises  *bool    `json:"ownerOnPremises"`
	OtherRules       string   `json:"otherRules"`
}

// Gate is when the gate is open.
type Gate struct {
	Access24h       *bool  `json:"access24h"`
	OpensAtMinutes  *int   `json:"opensAtMinutes"`
	ClosesAtMinutes *int   `json:"closesAtMinutes"`
	Notes           string `json:"notes"`
}

// Answered reports whether the gate question is answered: 24-hour access
// yes, or no with both times (required for every type).
func (g Gate) Answered() bool {
	if g.Access24h == nil {
		return false
	}
	return *g.Access24h || (g.OpensAtMinutes != nil && g.ClosesAtMinutes != nil)
}

// Terms are the availability date, the agreement terms and the hours to call.
type Terms struct {
	AvailableFrom   *time.Time `json:"availableFrom"`
	AgreementMonths *int       `json:"agreementMonths"`
	LockInMonths    *int       `json:"lockInMonths"`
	NoticeDays      *int       `json:"noticeDays"`
	CallWindow      string     `json:"callWindow"`
}

// Content is the 14-section listing form (section 5.1).
type Content struct {
	Category        *string       `json:"category"`
	Name            string        `json:"name"`
	Address         Address       `json:"address"`
	Keyword         string        `json:"keyword"`
	Aliases         []string      `json:"aliases"`
	Nearby          []NearbyPlace `json:"nearby"`
	Photos          []Photo       `json:"photos"`
	Specs           Specs         `json:"specs"`
	RoomOptions     []RoomOption  `json:"roomOptions"`
	Furnishing      *string       `json:"furnishing"`
	FurnishingItems []string      `json:"furnishingItems"`
	Amenities       []string      `json:"amenities"`
	Food            Food          `json:"food"`
	Rent            Rent          `json:"rent"`
	Rules           Rules         `json:"rules"`
	Gate            Gate          `json:"gate"`
	Terms           Terms         `json:"terms"`
	Description     string        `json:"description"`
}

// CategoryOr returns the category or "".
func (c *Content) CategoryOr() string {
	if c.Category == nil {
		return ""
	}
	return *c.Category
}

// HasRoomOptions reports a PG or hostel.
func (c *Content) HasRoomOptions() bool { return HasRoomOptions(c.CategoryOr()) }

// DisplayRentPaise is the rent shown on cards: the listing rent, or for a PG
// / hostel the lowest option with a free bed ('From X / month').
func (c *Content) DisplayRentPaise() *int64 {
	if !c.HasRoomOptions() {
		return c.Rent.RentPaise
	}
	var low *int64
	for _, o := range c.RoomOptions {
		if o.AvailableBeds > 0 && o.RentPaise != nil && (low == nil || *o.RentPaise < *low) {
			v := *o.RentPaise
			low = &v
		}
	}
	return low
}

// DisplayDepositPaise follows DisplayRentPaise: the deposit of the cheapest
// option with a free bed for PG / hostel.
func (c *Content) DisplayDepositPaise() *int64 {
	if !c.HasRoomOptions() {
		return c.Rent.DepositPaise
	}
	if o := c.lowestOption(); o != nil {
		return o.DepositPaise
	}
	return nil
}

func (c *Content) lowestOption() *RoomOption {
	var best *RoomOption
	for i := range c.RoomOptions {
		o := &c.RoomOptions[i]
		if o.AvailableBeds > 0 && o.RentPaise != nil && (best == nil || *o.RentPaise < *best.RentPaise) {
			best = o
		}
	}
	return best
}

// Cover is the cover photo: the one marked cover, else the first.
func (c *Content) Cover() *Photo {
	for i := range c.Photos {
		if c.Photos[i].IsCover {
			return &c.Photos[i]
		}
	}
	if len(c.Photos) > 0 {
		return &c.Photos[0]
	}
	return nil
}

// RoomOption finds an option by ID.
func (c *Content) RoomOption(id string) *RoomOption {
	for i := range c.RoomOptions {
		if c.RoomOptions[i].ID == id {
			return &c.RoomOptions[i]
		}
	}
	return nil
}

// SharingLabel is a human label for a room option ("Two sharing").
func SharingLabel(s string) string {
	switch s {
	case "single":
		return "Single room"
	case "twoSharing":
		return "Two sharing"
	case "threeSharing":
		return "Three sharing"
	case "fourPlus":
		return "Four or more sharing"
	}
	return ""
}
