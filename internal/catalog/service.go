package catalog

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/domain"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
)

// Service serves the app configuration, the form lists and the locations.
type Service struct {
	d   *core.Deps
	Loc *Locations
}

// New builds the catalog module on the shared location dictionary.
func New(d *core.Deps, loc *Locations) *Service { return &Service{d: d, Loc: loc} }

// Mount registers the configuration, catalog and location routes.
func (s *Service) Mount(r chi.Router) {
	r.Get("/config", httpx.H(s.handleConfig))
	r.Get("/catalog/categories", httpx.H(s.handleCategories))
	r.Get("/catalog/amenities", httpx.H(s.handleAmenities))
	r.Get("/locations/suggest", httpx.H(s.handleSuggest))
	r.Get("/locations/pincodes/{pin}", httpx.H(s.handlePincode))
	r.Get("/locations/regions", httpx.H(s.handleRegions))
}

// primeCityCount is how many popular cities the search area picker offers.
const primeCityCount = 12

// handleRegions is the search area picker: the popular cities first, then
// every state and union territory. A search needs one of them or a closer
// place, so it never reads all of India.
func (s *Service) handleRegions(w http.ResponseWriter, _ *http.Request) error {
	d := s.Loc.Dict()
	httpx.Public(w, time.Hour)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"primeCities": d.PrimeCities(primeCityCount), "states": d.States()})
	return nil
}

// Config is what the app needs to start: feature switches, fair-use limits,
// values and the minimum version (bm_api configFromJson).
func (s *Service) Config() map[string]any {
	st := s.d.S()
	var maintenance *string
	if m := st.String(settings.MaintenanceMessage); m != "" {
		maintenance = &m
	}
	return map[string]any{
		"features": map[string]bool{
			"tag":               st.Bool(settings.FeatureTag),
			"favourites":        st.Bool(settings.FeatureFavourites),
			"compare":           st.Bool(settings.FeatureCompare),
			"reviews":           st.Bool(settings.FeatureReviews),
			"roommateListings":  st.Bool(settings.FeatureRoommateListings),
			"savedSearchAlerts": st.Bool(settings.FeatureSavedSearchAlerts),
			"voiceSearch":       st.Bool(settings.FeatureVoiceSearch),
			"priceInsight":      st.Bool(settings.FeaturePriceInsight),
			"honestSignals":     st.Bool(settings.FeatureHonestSignals),
			"promoCodes":        st.Bool(settings.FeaturePromoCodes),
			"boost":             st.Bool(settings.FeatureBoost),
			"smsOtp":            st.Bool(settings.FeatureSMSOtp),
			"ekyc":              st.Bool(settings.FeatureEKYC),
			"googleSignIn":      st.Bool(settings.FeatureGoogleSignIn),
		},
		"fairUse": map[string]int{
			"showNumber":  st.Int(settings.FairShowNumber),
			"tags":        st.Int(settings.FairTags),
			"detailViews": st.Int(settings.FairDetailViews),
		},
		"maxPhotosPerListing":   st.Int(settings.MaxPhotos),
		"pausedRetentionDays":   st.Int(settings.PausedRetentionDays),
		"gstRateBasisPoints":    st.Int(settings.GSTRateBP),
		"grievanceOfficerName":  st.String(settings.GrievanceName),
		"grievanceOfficerEmail": st.String(settings.GrievanceEmail),
		"supportEmail":          st.String(settings.SupportEmail),
		"maintenanceMessage":    maintenance,
		"minAppVersion":         st.String(settings.MinAppVersion),
		"forceUpdate":           false, // decided per client version by the handler
	}
}

func (s *Service) handleConfig(w http.ResponseWriter, r *http.Request) error {
	cfg := s.Config()
	// Force update applies to this client's version only.
	min := s.d.S().String(settings.MinAppVersion)
	cfg["forceUpdate"] = s.d.S().Bool(settings.ForceUpdate) && versionBelow(httpx.ClientOf(r.Context()).Version, min)
	// The answer depends on the client's version, so only the client keeps
	// it: a shared cache would give one version's answer to another.
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.Header().Add("Vary", "X-Client-Version")
	httpx.WriteJSON(w, http.StatusOK, cfg)
	return nil
}

// versionBelow compares dotted versions part by part as numbers, so "1.0.9"
// is below "1.0.10", and ignores the build number after "+". An unknown
// client version is never forced.
func versionBelow(v, min string) bool {
	if v == "" || min == "" {
		return false
	}
	v, _, _ = strings.Cut(v, "+")
	min, _, _ = strings.Cut(min, "+")
	a, b := strings.Split(v, "."), strings.Split(min, ".")
	for i := 0; i < max(len(a), len(b)); i++ {
		x, y := part(a, i), part(b, i)
		if x != y {
			return x < y
		}
	}
	return false
}

func part(p []string, i int) int {
	if i >= len(p) {
		return 0
	}
	n := 0
	for _, r := range p[i] {
		if r < '0' || r > '9' {
			break
		}
		n = n*10 + int(r-'0')
		if n > 1_000_000 {
			break
		}
	}
	return n
}

type item struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

func (s *Service) items(ctx context.Context, kind string) ([]item, error) {
	rows, err := s.d.Pool.Query(ctx, `SELECT code, label FROM catalog.items WHERE kind = $1 AND active ORDER BY position, code`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []item{}
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.Code, &it.Label); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Service) handleAmenities(w http.ResponseWriter, r *http.Request) error {
	amenities, err := s.items(r.Context(), "amenity")
	if err != nil {
		return err
	}
	furnishing, err := s.items(r.Context(), "furnishing")
	if err != nil {
		return err
	}
	httpx.Public(w, 5*time.Minute)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"amenities": amenities, "furnishingItems": furnishing})
	return nil
}

func (s *Service) handleCategories(w http.ResponseWriter, r *http.Request) error {
	st := s.d.S()
	out := []string{}
	for _, c := range domain.Categories {
		if c == "roommate" && !st.Bool(settings.FeatureRoommateListings) {
			continue
		}
		out = append(out, c)
	}
	httpx.Public(w, 5*time.Minute)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": out})
	return nil
}

func (s *Service) handleSuggest(w http.ResponseWriter, r *http.Request) error {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if text.Len(q) > 60 {
		return apperr.Field("q", "Too long.")
	}
	// Every keystroke: limited in process, no Redis round trip (section 22.1).
	if err := s.d.LimitLocal(r.Context(), "suggest", s.d.S().Int(settings.RateSuggest)); err != nil {
		return err
	}
	places := s.Loc.Dict().Suggest(q, r.URL.Query().Get("cityId"), 8)
	if places == nil {
		places = []*Place{}
	}
	httpx.Public(w, 5*time.Minute)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"items": places})
	return nil
}

// PincodeInfo is a PIN code's city, district, state and localities.
type PincodeInfo struct {
	Pincode    string   `json:"pincode"`
	City       string   `json:"city"`
	District   string   `json:"district"`
	State      string   `json:"state"`
	Localities []string `json:"localities"`
}

// Pincode looks up a PIN code (India Post directory plus curated localities).
func (s *Service) Pincode(ctx context.Context, pin string) (*PincodeInfo, error) {
	if !text.Pincode(pin) {
		return nil, apperr.New(apperr.NotFound)
	}
	info := &PincodeInfo{Pincode: pin, Localities: []string{}}
	rows, err := s.d.Pool.Query(ctx, `SELECT office_name, district, state FROM catalog.pincodes WHERE pincode = $1 AND active ORDER BY office_name`, pin)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for rows.Next() {
		var office string
		if err := rows.Scan(&office, &info.District, &info.State); err != nil {
			rows.Close()
			return nil, err
		}
		name := cleanOffice(office)
		if !seen[strings.ToLower(name)] {
			seen[strings.ToLower(name)] = true
			info.Localities = append(info.Localities, name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Curated localities lead; their city names the PIN code's city.
	rows, err = s.d.Pool.Query(ctx, `SELECT l.name, c.name, c.state FROM catalog.localities l JOIN catalog.cities c ON c.id = l.city_id
		WHERE l.pincodes @> ARRAY[$1::text] AND l.active ORDER BY l.popularity DESC, l.name`, pin)
	if err != nil {
		return nil, err
	}
	var curated []string
	for rows.Next() {
		var name, city, state string
		if err := rows.Scan(&name, &city, &state); err != nil {
			rows.Close()
			return nil, err
		}
		if info.City == "" {
			info.City, info.State = city, state
		}
		if !seen[strings.ToLower(name)] {
			seen[strings.ToLower(name)] = true
			curated = append(curated, name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	info.Localities = append(curated, info.Localities...)
	if info.State == "" {
		return nil, apperr.New(apperr.NotFound)
	}
	if info.City == "" {
		info.City = info.District
	}
	return info, nil
}

// cleanOffice turns "Salt Lake Sector-1 S.O" into "Salt Lake Sector-1".
func cleanOffice(name string) string {
	n := strings.TrimSpace(name)
	for _, suffix := range []string{" B.O", " S.O", " H.O", " BO", " SO", " HO", " G.P.O.", " GPO"} {
		if strings.HasSuffix(strings.ToUpper(n), suffix) {
			n = strings.TrimSpace(n[:len(n)-len(suffix)])
			break
		}
	}
	return n
}

func (s *Service) handlePincode(w http.ResponseWriter, r *http.Request) error {
	if err := s.d.LimitLocal(r.Context(), "pincode", 60); err != nil {
		return err
	}
	info, err := s.Pincode(r.Context(), chi.URLParam(r, "pin"))
	if err != nil {
		return err
	}
	httpx.Public(w, time.Hour)
	httpx.WriteJSON(w, http.StatusOK, info)
	return nil
}
