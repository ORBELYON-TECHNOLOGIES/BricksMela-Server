package domain

import (
	"math"
	"slices"
	"strings"
	"time"

	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/text"
)

// Limits of section 5.3 (mirrored by the app's ListingLimits).
const (
	RentMinPaise           = 500 * 100
	RentMaxPaise           = 1_000_000 * 100
	DepositMaxRentMultiple = 24
	MaxAgreementMonths     = 11
	AvailableFromMaxDays   = 90
	MaxNearby              = 10
	MaxRoomOptions         = 8
	MinAliases             = 1
	MaxAliases             = 5
	NameMax                = 80
	AliasMax               = 40
	KeywordMax             = 40
	DescriptionMax         = 2000
	ShortTextMax           = 200
	AddressMax             = 300
	MaxMoneyPaise          = 100_000_000 * 100 // sanity ceiling for any amount
)

// Issue is why a listing cannot be submitted; the name matches the app's
// ListingIssue so the form opens the right section.
type Issue string

// Sanitize cleans what a publisher sent before it is stored: control
// characters removed, contact details scrubbed from free text (section 6.5),
// unknown enum values and duplicates dropped, text cut to its limit, and
// server-owned fields reset. It never fails: limits that make a listing
// unsubmittable are reported by Validate.
func Sanitize(c *Content, maxPhotos int) {
	c.Category = known(c.Category, Categories)
	c.Name = cut(text.CollapseSpaces(text.Clean(c.Name)), NameMax+20)
	sanitizeAddress(&c.Address)
	c.Keyword = cut(text.CollapseSpaces(text.Clean(c.Keyword)), KeywordMax+20)
	c.Aliases = cleanList(c.Aliases, AliasMax+20, 20)
	c.Nearby = sanitizeNearby(c.Nearby)
	c.Photos = sanitizePhotos(c.Photos, maxPhotos)
	sanitizeSpecs(&c.Specs)
	sanitizeRoomOptions(c)
	c.Furnishing = known(c.Furnishing, Furnishings)
	c.FurnishingItems = cleanCodes(c.FurnishingItems)
	c.Amenities = cleanCodes(c.Amenities)
	sanitizeFood(&c.Food)
	sanitizeRent(&c.Rent)
	c.Rules.WhoCanStay = keepKnown(c.Rules.WhoCanStay, TenantPreferences)
	c.Rules.Gender = known(c.Rules.Gender, Genders)
	c.Rules.OtherRules = cut(text.Scrub(text.Clean(c.Rules.OtherRules)), 500)
	sanitizeGate(&c.Gate)
	t := &c.Terms
	t.AgreementMonths = boundInt(t.AgreementMonths, 1, 60)
	t.LockInMonths = boundInt(t.LockInMonths, 0, 60)
	t.NoticeDays = boundInt(t.NoticeDays, 0, 365)
	t.CallWindow = cut(text.Clean(t.CallWindow), 80)
	c.Description = cut(text.Scrub(text.Clean(c.Description)), DescriptionMax+500)
}

// known keeps a value only if it is one of set.
func known(v *string, set []string) *string {
	if v != nil && !In(*v, set) {
		return nil
	}
	return v
}

func sanitizeAddress(a *Address) {
	a.FullAddress = cut(text.Clean(a.FullAddress), AddressMax)
	a.Pincode = strings.TrimSpace(a.Pincode)
	a.Locality = cut(text.CollapseSpaces(text.Clean(a.Locality)), 100)
	a.City = cut(text.CollapseSpaces(text.Clean(a.City)), 100)
	a.District = cut(text.CollapseSpaces(text.Clean(a.District)), 100)
	a.State = cut(text.CollapseSpaces(text.Clean(a.State)), 100)
	a.Street = cut(text.Clean(a.Street), ShortTextMax)
	a.Landmark = cut(text.Clean(a.Landmark), ShortTextMax)
	a.FloorLabel = cut(text.Clean(a.FloorLabel), 60)
	a.Directions = cut(text.Scrub(text.Clean(a.Directions)), 500)
	if a.GPS != nil && !validGPS(*a.GPS) {
		a.GPS = nil
	}
	a.HasExactGPS = a.GPS != nil
}

func sanitizeNearby(list []NearbyPlace) []NearbyPlace {
	var out []NearbyPlace
	for _, n := range list {
		n.Name = cut(text.CollapseSpaces(text.Clean(n.Name)), 80)
		// Place IDs look like "loc:<uuid>" or "area:<pin>:<slug>"; the server
		// checks them against the place list at submission.
		if len(n.PlaceID) > 120 || strings.ContainsAny(n.PlaceID, " \t\n") {
			n.PlaceID = ""
		}
		if n.Name == "" || !In(n.Category, NearbyCategories) || !In(n.Band, DistanceBands) {
			continue
		}
		out = append(out, n)
	}
	return capLen(out, MaxNearby+5)
}

// sanitizePhotos drops duplicates and unknown labels, keeps one cover and
// clears every server-owned field (URLs, blur-hash, size): only the server
// fills them, from processed photos.
func sanitizePhotos(list []Photo, maxPhotos int) []Photo {
	seen := map[string]bool{}
	var out []Photo
	cover := false
	for _, p := range list {
		if p.ID == "" || seen[p.ID] || !In(p.Label, PhotoLabels) {
			continue
		}
		seen[p.ID] = true
		p.URL, p.ThumbURL, p.BlurHash, p.Bytes = nil, nil, nil, 0
		p.IsCover = p.IsCover && !cover
		cover = cover || p.IsCover
		out = append(out, p)
	}
	return capLen(out, maxPhotos+5)
}

func sanitizeSpecs(s *Specs) {
	s.BHK = known(s.BHK, BHKTypes)
	s.LivingRooms = boundInt(s.LivingRooms, 0, 20)
	s.Washrooms = boundInt(s.Washrooms, 0, 20)
	s.AreaSqft = boundInt(s.AreaSqft, 1, 100_000)
	s.Floor = boundInt(s.Floor, -3, 200)
	s.TotalFloors = boundInt(s.TotalFloors, 0, 200)
	s.PropertyAgeYears = boundInt(s.PropertyAgeYears, 0, 200)
	s.Capacity = boundInt(s.Capacity, 1, 5000)
	s.Facing = cut(text.Clean(s.Facing), 40)
}

// sanitizeRoomOptions keeps PG / hostel room options with unique IDs, and
// unlinks photos from options that do not exist.
func sanitizeRoomOptions(c *Content) {
	var options []RoomOption
	ids := map[string]bool{}
	for _, o := range c.RoomOptions {
		o.ID = strings.TrimSpace(o.ID)
		if o.ID == "" || len(o.ID) > 64 || ids[o.ID] {
			continue
		}
		ids[o.ID] = true
		o.Sharing = known(o.Sharing, SharingTypes)
		o.RentPaise = boundMoney(o.RentPaise)
		o.DepositPaise = boundMoney(o.DepositPaise)
		o.AvailableBeds = max(0, min(o.AvailableBeds, 10_000))
		options = append(options, o)
	}
	c.RoomOptions = capLen(options, MaxRoomOptions+5)
	if !c.HasRoomOptions() {
		c.RoomOptions = nil
	}
	for i := range c.Photos {
		if id := c.Photos[i].RoomOptionID; id != nil && !ids[*id] {
			c.Photos[i].RoomOptionID = nil
		}
	}
}

func sanitizeFood(f *Food) {
	f.Availability = known(f.Availability, FoodAvailability)
	f.Meals = keepKnown(f.Meals, MealTypes)
	f.Diet = known(f.Diet, DietTypes)
	f.ExtraCostPaise = boundMoney(f.ExtraCostPaise)
}

func sanitizeRent(r *Rent) {
	r.RentPaise = boundMoney(r.RentPaise)
	r.DepositPaise = boundMoney(r.DepositPaise)
	r.DepositTerms = cut(text.Scrub(text.Clean(r.DepositTerms)), 500)
	r.AdvanceRentMonths = boundInt(r.AdvanceRentMonths, 0, 12)
	r.MaintenancePaise = boundMoney(r.MaintenancePaise)
	r.ElectricityNote = cut(text.Scrub(text.Clean(r.ElectricityNote)), ShortTextMax)
	r.WaterNote = cut(text.Scrub(text.Clean(r.WaterNote)), ShortTextMax)
	r.OneTimeChargesPaise = boundMoney(r.OneTimeChargesPaise)
	r.BrokeragePaise = boundMoney(r.BrokeragePaise)
	r.BrokerageNote = cut(text.Scrub(text.Clean(r.BrokerageNote)), ShortTextMax)
}

func sanitizeGate(g *Gate) {
	g.OpensAtMinutes = boundInt(g.OpensAtMinutes, 0, 1439)
	g.ClosesAtMinutes = boundInt(g.ClosesAtMinutes, 0, 1439)
	if g.Access24h != nil && *g.Access24h {
		g.OpensAtMinutes, g.ClosesAtMinutes = nil, nil
	}
	g.Notes = cut(text.Scrub(text.Clean(g.Notes)), ShortTextMax)
}

// Validate returns why a listing cannot be submitted (section 5.3); empty
// means it can. Issues come in form order, so the app can open the first
// incomplete section.
func Validate(c *Content, role string, now time.Time, maxPhotos int) []Issue {
	var v issueList
	v.basics(c, role, maxPhotos)
	v.pricing(c, role)
	v.terms(c, now)
	return v
}

// issueList collects issues once each, in the order found.
type issueList []Issue

func (v *issueList) add(i Issue) {
	if !slices.Contains(*v, i) {
		*v = append(*v, i)
	}
}

func (v *issueList) when(cond bool, i Issue) {
	if cond {
		v.add(i)
	}
}

// basics: category, name, address and search keywords, nearby places and
// photos.
func (v *issueList) basics(c *Content, role string, maxPhotos int) {
	cat := c.CategoryOr()
	v.when(cat == "", "categoryMissing")
	v.when(cat != "" && role == "tenant" && cat != "roommate", "categoryNotAllowed") // tenants post Room / Roommate only (LIST-02)
	v.when(c.Name == "", "nameMissing")
	v.when(text.Len(c.Name) > NameMax, "nameTooLong")
	v.when(c.Address.FullAddress == "", "addressMissing")
	v.when(!text.Pincode(c.Address.Pincode), "pincodeInvalid")
	v.when(c.Address.Locality == "", "localityMissing")
	v.when(c.Keyword == "" || text.Len(c.Keyword) > KeywordMax, "keywordMissing")
	v.when(len(c.Aliases) < MinAliases, "aliasesMissing")
	v.when(len(c.Aliases) > MaxAliases, "tooManyAliases")
	for _, a := range c.Aliases {
		v.when(text.Len(a) > AliasMax, "aliasTooLong")
	}
	v.when(len(c.Nearby) > MaxNearby, "tooManyNearby")
	v.when(len(c.Photos) == 0, "photoMissing")
	v.when(len(c.Photos) > maxPhotos, "tooManyPhotos")
}

// pricing: room options (PG / hostel) or room type and rent, furnishing,
// electricity and a broker's fee (BR-06).
func (v *issueList) pricing(c *Content, role string) {
	if c.HasRoomOptions() {
		v.when(len(c.RoomOptions) == 0, "roomOptionMissing")
		v.when(len(c.RoomOptions) > MaxRoomOptions, "tooManyRoomOptions")
		for _, o := range c.RoomOptions {
			if !o.Complete() {
				v.add("roomOptionIncomplete")
				continue
			}
			for _, i := range moneyIssues(o.RentPaise, o.DepositPaise) {
				v.add(i)
			}
		}
	} else {
		v.when(c.Specs.BHK == nil, "roomTypeMissing")
		for _, i := range moneyIssues(c.Rent.RentPaise, c.Rent.DepositPaise) {
			v.add(i)
		}
	}
	v.when(c.Furnishing == nil, "furnishingMissing")
	v.when(c.Rent.ElectricityIncluded == nil, "electricityMissing")
	v.when(role == "broker" && c.Rent.BrokeragePaise == nil && strings.TrimSpace(c.Rent.BrokerageNote) == "", "brokerageMissing")
}

// terms: who can stay, gate timings, availability window, agreement length
// (BR-25: at most 11 months) and description length.
func (v *issueList) terms(c *Content, now time.Time) {
	v.when(len(c.Rules.WhoCanStay) == 0, "whoCanStayMissing")
	v.when(!c.Gate.Answered(), "gateMissing")
	if c.Terms.AvailableFrom == nil {
		v.add("availableFromMissing")
	} else {
		ahead := int(math.Round(ist.Date(*c.Terms.AvailableFrom).Sub(ist.Date(now)).Hours() / 24))
		v.when(ahead < 0 || ahead > AvailableFromMaxDays, "availableFromOutOfRange")
	}
	m := c.Terms.AgreementMonths
	v.when(m != nil && *m > MaxAgreementMonths, "agreementTooLong")
	v.when(text.Len(c.Description) > DescriptionMax, "descriptionTooLong")
}

func moneyIssues(rent, deposit *int64) []Issue {
	var out []Issue
	switch {
	case rent == nil:
		out = append(out, "rentMissing")
	case *rent < RentMinPaise || *rent > RentMaxPaise:
		out = append(out, "rentOutOfRange")
	}
	switch {
	case deposit == nil:
		out = append(out, "depositMissing")
	case rent != nil && (*deposit < 0 || *deposit > *rent*DepositMaxRentMultiple):
		out = append(out, "depositOutOfRange")
	}
	return out
}

// Strength is listing strength (section 5.4): photos 40% (8% per photo, full
// at 5) plus optional fields 60% (the share of applicable ones filled).
func Strength(c *Content) int {
	photos := min(len(c.Photos)*8, 40)
	shared := SharedHousing(c.CategoryOr())
	furnished := c.Furnishing != nil && (*c.Furnishing == "furnished" || *c.Furnishing == "semiFurnished")
	fields := []bool{
		c.Address.Street != "",
		c.Address.Landmark != "",
		c.Address.Directions != "",
		c.Address.HasExactGPS,
		len(c.Nearby) > 0,
		c.Specs.AreaSqft != nil,
		c.Specs.Washrooms != nil,
		c.Specs.Floor != nil,
		len(c.Amenities) > 0,
	}
	if furnished {
		fields = append(fields, len(c.FurnishingItems) > 0)
	}
	if shared {
		fields = append(fields, c.Food.Availability != nil, c.Rules.Gender != nil)
	}
	fields = append(fields,
		c.Rent.AdvanceRentMonths != nil,
		c.Rent.FirstMonthAtMoveIn != nil,
		c.Rent.MaintenanceIncluded != nil,
		c.Rent.Negotiable != nil,
		c.Rent.DepositTerms != "",
		c.Rules.Visitors != nil,
		c.Rules.Smoking != nil,
		c.Rules.Pets != nil,
		c.Rules.NonVegCooking != nil,
		c.Rules.OwnerOnPremises != nil,
		c.Terms.AgreementMonths != nil,
		c.Terms.NoticeDays != nil,
		c.Terms.LockInMonths != nil,
		c.Terms.CallWindow != "",
		c.Description != "",
	)
	filled := 0
	for _, f := range fields {
		if f {
			filled++
		}
	}
	optional := int(math.Round(60 * float64(filled) / float64(len(fields))))
	return min(photos+optional, 100)
}

// MoveIn is the total move-in cost (LIST-07): deposit + advance rent + first
// month's rent when payable at move-in + brokerage + one-time charges,
// without double counting. Unknown amounts are 'not stated', never zero.
type MoveIn struct {
	Items     map[string]int64 `json:"items"`
	NotStated []string         `json:"notStated"`
}

// Total is the sum of the stated items.
func (m MoveIn) Total() int64 {
	var t int64
	for _, v := range m.Items {
		t += v
	}
	return t
}

// ComputeMoveIn works out the move-in cost of a listing, or of one room
// option when option is given.
func ComputeMoveIn(c *Content, publisherRole string, option *RoomOption) MoveIn {
	m := MoveIn{Items: map[string]int64{}, NotStated: []string{}}
	rent := c.DisplayRentPaise()
	deposit := c.DisplayDepositPaise()
	if option != nil {
		rent, deposit = option.RentPaise, option.DepositPaise
	}
	if deposit == nil {
		m.NotStated = append(m.NotStated, "deposit")
	} else {
		m.Items["deposit"] = *deposit
	}
	months := c.Rent.AdvanceRentMonths
	switch {
	case months == nil || rent == nil:
		m.NotStated = append(m.NotStated, "advanceRent")
	case *months > 0:
		m.Items["advanceRent"] = int64(*months) * *rent
	}
	// Advance rent already covers the first month, so it is not added twice.
	if months == nil || *months == 0 {
		switch f := c.Rent.FirstMonthAtMoveIn; {
		case f == nil:
			m.NotStated = append(m.NotStated, "firstMonthRent")
		case *f && rent == nil:
			m.NotStated = append(m.NotStated, "firstMonthRent")
		case *f:
			m.Items["firstMonthRent"] = *rent
		}
	}
	if b := c.Rent.BrokeragePaise; b != nil {
		if *b > 0 {
			m.Items["brokerage"] = *b
		}
	} else if publisherRole == "broker" || c.Rent.BrokerageNote != "" {
		m.NotStated = append(m.NotStated, "brokerage")
	}
	if o := c.Rent.OneTimeChargesPaise; o == nil {
		m.NotStated = append(m.NotStated, "oneTimeCharges")
	} else if *o > 0 {
		m.Items["oneTimeCharges"] = *o
	}
	return m
}

var visibleStatuses = []string{Live, LiveNotConfirmed, PausedNotConfirmed}

// Final reports whether the status can never change again: a moderator's
// rejection or a deletion (BR-22).
func Final(status string) bool { return status == Rejected || status == Deleted }

// Allowed reports a permitted status change (section 5.9), mirroring the
// app's ListingTransitions.
func Allowed(from, to string) bool {
	if from == to {
		return false
	}
	if to == Deleted {
		return from != Deleted
	}
	if Final(from) {
		return false
	}
	visible := slices.Contains(visibleStatuses, from)
	switch to {
	case PendingReview:
		return from == Draft || from == ChangesRequested || visible
	case ChangesRequested:
		return from == PendingReview
	case Rejected:
		return from == PendingReview || from == Suspended
	case Live:
		return slices.Contains([]string{PendingReview, LiveNotConfirmed, PausedNotConfirmed, PausedByPublisher,
			Full, Rented, Suspended, PausedPlanExpired}, from)
	case LiveNotConfirmed:
		return from == Live
	case PausedNotConfirmed:
		return from == LiveNotConfirmed
	case PausedByPublisher, Full, Rented:
		return visible
	case Suspended:
		return from != Draft
	case PausedPlanExpired:
		return from != Draft && from != Suspended
	}
	return false
}

// CanEdit reports whether the listing may be edited: not when final,
// suspended or paused for an expired plan.
func CanEdit(status string) bool {
	return !Final(status) && status != Suspended && status != PausedPlanExpired
}

// NeedsReview reports whether an edit returns a live listing to Pending
// Review with a new signature: a change to category, address / PIN code /
// locality, keyword or aliases (section 5.8).
func NeedsReview(before, after *Content) bool {
	if before.CategoryOr() != after.CategoryOr() {
		return true
	}
	a, b := before.Address, after.Address
	if a.FullAddress != b.FullAddress || a.Pincode != b.Pincode || a.Locality != b.Locality {
		return true
	}
	if before.Keyword != after.Keyword {
		return true
	}
	return !slices.Equal(before.Aliases, after.Aliases)
}

// Helpers

func cut(s string, n int) string {
	if text.Len(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n]))
}

func cleanList(in []string, maxLen, maxItems int) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, s := range in {
		s = cut(text.CollapseSpaces(text.Clean(s)), maxLen)
		k := strings.ToLower(s)
		if s == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
		if len(out) == maxItems {
			break
		}
	}
	return out
}

// cleanCodes keeps short catalogue codes (letters and digits), deduplicated.
func cleanCodes(in []string) []string {
	out := []string{}
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || len(s) > 40 || slices.Contains(out, s) || strings.IndexFunc(s, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
		}) >= 0 {
			continue
		}
		out = append(out, s)
		if len(out) == 60 {
			break
		}
	}
	return out
}

func keepKnown(in, set []string) []string {
	out := []string{}
	for _, s := range in {
		if In(s, set) && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func capLen[T any](s []T, n int) []T {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func boundInt(v *int, lo, hi int) *int {
	if v == nil || *v < lo || *v > hi {
		return nil
	}
	return v
}

func boundMoney(v *int64) *int64 {
	if v == nil || *v < 0 || *v > MaxMoneyPaise {
		return nil
	}
	return v
}

func validGPS(g GPS) bool {
	// India's bounding box, with margin; anything else is not a real pin here.
	return g.Lat >= 6 && g.Lat <= 37.5 && g.Lng >= 68 && g.Lng <= 97.5 && !math.IsNaN(g.Lat) && !math.IsNaN(g.Lng)
}
