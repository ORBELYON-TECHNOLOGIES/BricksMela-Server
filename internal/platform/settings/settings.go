// Package settings is the Super Admin control panel's data (section 7,
// BR-31): every feature switch, limit and weight, with its label, group and
// bounds defined here so a new setting needs no app release. Values live in
// admin.settings; each API instance keeps a snapshot in memory and reloads it
// within seconds of a change.
package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Kind string

const (
	Toggle Kind = "toggle"
	Number Kind = "number"
	Choice Kind = "choice"
	Text   Kind = "text"
)

// Def describes one setting.
type Def struct {
	Key         string
	Group       string
	Label       string
	Description string
	Kind        Kind
	Default     any // bool, int or string by Kind
	Min, Max    int
	Options     []string
}

// Keys. Grouped as in section 7.
const (
	FeatureTag                = "feature.tag"
	FeatureFavourites         = "feature.favourites"
	FeatureCompare            = "feature.compare"
	FeatureReviews            = "feature.reviews"
	FeatureReplies            = "feature.replies"
	FeatureRoommateListings   = "feature.roommateListings"
	FeatureSavedSearchAlerts  = "feature.savedSearchAlerts"
	FeatureVoiceSearch        = "feature.voiceSearch"
	FeaturePriceInsight       = "feature.priceInsight"
	FeatureHonestSignals      = "feature.honestSignals"
	FeaturePromoCodes         = "feature.promoCodes"
	FeatureBoost              = "feature.boost"
	FeatureSMSOtp             = "feature.smsOtp"
	FeatureEKYC               = "feature.ekyc"
	FeaturePhotoSafety        = "feature.photoSafety"
	FeaturePromoNotifications = "feature.promoNotifications"
	FeatureGoogleSignIn       = "feature.googleSignIn"
	FeatureWhatsAppNotices    = "feature.whatsappNotifications"
	FeatureSMSNotices         = "feature.smsNotifications"

	GoLiveMode       = "moderation.goLiveMode"
	AutoLiveMinutes  = "moderation.autoLiveMinutes"
	QueueAmberHours  = "moderation.amberHours"
	QueueRedHours    = "moderation.redHours"
	ReportThreshold  = "moderation.reportThreshold"
	ReportWindowDays = "moderation.reportWindowDays"

	GSTRateBP     = "gst.rateBasisPoints"
	GSTIN         = "gst.gstin"
	GSTSACCode    = "gst.sacCode"
	GSTState      = "gst.registeredState"
	GSTStateCode  = "gst.registeredStateCode"
	GSTLegalName  = "gst.legalName"
	InvoicePrefix = "gst.invoicePrefix"

	// InvoiceWhatsAppTemplate sends each tax invoice and credit note as a
	// PDF on WhatsApp (with the WhatsApp notifications switch on).
	InvoiceWhatsAppTemplate = "payments.invoiceWhatsAppTemplate"

	PausedRetentionDays = "retention.pausedPlanExpiredDays"
	DraftLifetimeDays   = "retention.draftLifetimeDays"

	FairShowNumber  = "fairUse.showNumberPerDay"
	FairTags        = "fairUse.tagsPerDay"
	FairDetailViews = "fairUse.detailViewsPerDay"

	MaxDevices       = "devices.maxPerAccount"
	QuietStartMinute = "alerts.quietStartMinute"
	QuietEndMinute   = "alerts.quietEndMinute"

	MaxPhotos         = "listing.maxPhotos"
	NewListingsPerDay = "listings.newPerDay"

	PhotoNudityThreshold = "photoSafety.nudityThresholdPct"

	ReminderDays     = "availability.reminderDays"
	NotConfirmedDays = "availability.notConfirmedDays"
	PauseDays        = "availability.pauseDays"

	MaxSavedSearches = "savedSearch.maxPerTenant"
	AlertsPerDay     = "savedSearch.alertsPerDay"

	OTPValidityMinutes = "whatsappOtp.validityMinutes"
	OTPAttempts        = "whatsappOtp.attempts"
	OTPPerDay          = "whatsappOtp.perDay"
	OTPResendSeconds   = "whatsappOtp.resendSeconds"

	BoostSlotFirst  = "boost.slotFirst"
	BoostSlotSecond = "boost.slotSecond"
	BoostCarousel   = "boost.carouselSize"

	WeightRelevance = "bestMatch.relevance"
	WeightDistance  = "bestMatch.distance"
	WeightBudget    = "bestMatch.budgetFit"
	WeightFreshness = "bestMatch.freshness"
	WeightQuality   = "bestMatch.quality"

	SignalMinViewers = "signals.minViewers"
	SignalMinSaves   = "signals.minSaves"

	MaintenanceMessage = "app.maintenanceMessage"
	MinAppVersion      = "app.minVersion"
	ForceUpdate        = "app.forceUpdate"

	GrievanceName  = "support.grievanceOfficerName"
	GrievanceEmail = "support.grievanceOfficerEmail"
	SupportEmail   = "support.email"

	RateSearch       = "rate.searchPerMinute"
	RateScrape       = "rate.scrapePer5Minutes"
	RateSuggest      = "rate.suggestionsPerMinute"
	RateDetails      = "rate.detailsPerMinute"
	RateShowNumber   = "rate.showNumberPerMinute"
	RateTag          = "rate.tagPerMinute"
	RateUploads      = "rate.uploadUrlsPerMinute"
	RateWrites       = "rate.listingWritesPerMinute"
	RateReviewsDay   = "rate.reviewsPerDay"
	RateReportsDay   = "rate.reportsPerDay"
	RateTicketsDay   = "rate.ticketsPerDay"
	RateEmailOTPHour = "rate.emailOtpPerHour"
	RateSignInFails  = "rate.signInFailures"
)

func toggle(key, group, label string, on bool) Def {
	return Def{Key: key, Group: group, Label: label, Kind: Toggle, Default: on}
}

func number(key, group, label string, def, lo, hi int) Def {
	return Def{Key: key, Group: group, Label: label, Kind: Number, Default: def, Min: lo, Max: hi}
}

func textDef(key, group, label, def string) Def {
	return Def{Key: key, Group: group, Label: label, Kind: Text, Default: def}
}

// Defs are every setting with its launch value (section 7).
var Defs = append([]Def{
	toggle(FeatureTag, "Features", "Tag", true),
	toggle(FeatureFavourites, "Features", "Favourites", true),
	toggle(FeatureCompare, "Features", "Compare", true),
	toggle(FeatureReviews, "Features", "Reviews", true),
	toggle(FeatureReplies, "Features", "Review replies", true),
	toggle(FeatureRoommateListings, "Features", "Roommate listings", true),
	toggle(FeatureSavedSearchAlerts, "Features", "Saved-search alerts", true),
	toggle(FeatureVoiceSearch, "Features", "Voice search", true),
	toggle(FeaturePriceInsight, "Features", "Price insight", true),
	toggle(FeatureHonestSignals, "Features", "Honest signals", true),
	toggle(FeaturePromoCodes, "Features", "Promo codes", true),
	toggle(FeatureBoost, "Features", "Boost", false),
	toggle(FeatureSMSOtp, "Features", "SMS OTP", false),
	toggle(FeatureEKYC, "Features", "e-KYC", false),
	toggle(FeaturePhotoSafety, "Features", "Photo safety check", true),
	toggle(FeaturePromoNotifications, "Features", "Promotional notifications", true),
	toggle(FeatureGoogleSignIn, "Features", "Google sign-in", true),
	toggle(FeatureWhatsAppNotices, "Features", "WhatsApp notifications", false),
	toggle(FeatureSMSNotices, "Features", "SMS notifications", false),

	{Key: GoLiveMode, Group: "Moderation", Label: "Go-live mode", Kind: Choice, Default: "autoLive",
		Options:     []string{"autoLive", "manual", "ekyc"},
		Description: "Auto-live after the wait below, manual approval, or auto-live for e-KYC verified publishers only."},
	number(AutoLiveMinutes, "Moderation", "Auto-live wait (minutes)", 60, 0, 1440),
	number(QueueAmberHours, "Moderation", "Queue amber after (hours)", 12, 1, 72),
	number(QueueRedHours, "Moderation", "Queue red after (hours)", 24, 1, 96),
	number(ReportThreshold, "Moderation", "Reports before automatic suspension", 3, 1, 50),
	number(ReportWindowDays, "Moderation", "Report window (days)", 7, 1, 90),

	number(GSTRateBP, "GST", "GST rate (basis points)", 1800, 0, 2800),
	textDef(GSTIN, "GST", "BricksMela GSTIN", ""),
	textDef(GSTSACCode, "GST", "SAC code", ""),
	textDef(GSTState, "GST", "Registered state", ""),
	textDef(GSTStateCode, "GST", "Registered state code (2 digits)", ""),
	textDef(GSTLegalName, "GST", "Legal name on invoices", "ORBELYON TECHNOLOGIES"),
	textDef(InvoicePrefix, "GST", "Invoice prefix", "BM"),

	{Key: InvoiceWhatsAppTemplate, Group: "Payments", Label: "WhatsApp template for invoices", Kind: Text, Default: "",
		Description: "Approved utility template with a document header and one body variable (the invoice number); empty: invoices go by email only."},

	number(PausedRetentionDays, "Retention", "Days a 'Paused - plan expired' listing is kept", 7, 1, 90),
	number(DraftLifetimeDays, "Retention", "Draft lifetime (days)", 30, 1, 365),

	number(FairShowNumber, "Fair use", "'Show number' taps per day", 40, 1, 1000),
	number(FairTags, "Fair use", "Tags per day", 20, 1, 500),
	number(FairDetailViews, "Fair use", "Listing detail views per day", 300, 10, 10000),

	number(MaxDevices, "Devices", "Devices per account", 2, 1, 5),
	number(QuietStartMinute, "Devices", "Quiet hours start (minutes after midnight IST)", 22*60, 0, 1439),
	number(QuietEndMinute, "Devices", "Quiet hours end (minutes after midnight IST)", 8*60, 0, 1439),

	number(MaxPhotos, "Listings", "Photos per listing", 10, 1, 30),
	number(NewListingsPerDay, "Listings", "New listings per publisher per day", 20, 1, 500),
	number(PhotoNudityThreshold, "Listings", "Photo safety: nudity score that holds a photo (%)", 80, 30, 99),

	number(ReminderDays, "Availability", "Days to availability reminder", 7, 1, 60),
	number(NotConfirmedDays, "Availability", "Days after reminder to 'Not confirmed'", 3, 1, 30),
	number(PauseDays, "Availability", "Days after reminder to pause", 14, 1, 60),

	number(MaxSavedSearches, "Saved searches", "Saved searches per tenant", 10, 1, 50),
	number(AlertsPerDay, "Saved searches", "Alert pushes per day", 3, 0, 20),

	number(OTPValidityMinutes, "WhatsApp OTP", "Code validity (minutes)", 10, 2, 30),
	number(OTPAttempts, "WhatsApp OTP", "Attempts per code", 5, 1, 10),
	number(OTPPerDay, "WhatsApp OTP", "Codes per number per day", 5, 1, 20),
	number(OTPResendSeconds, "WhatsApp OTP", "Resend after (seconds)", 60, 15, 600),

	number(BoostSlotFirst, "Boost", "First Featured position", 1, 1, 20),
	number(BoostSlotSecond, "Boost", "Second Featured position", 6, 1, 20),
	number(BoostCarousel, "Boost", "Home carousel size", 10, 0, 30),

	number(WeightRelevance, "Best Match", "Relevance weight (%)", 30, 0, 100),
	number(WeightDistance, "Best Match", "Distance weight (%)", 25, 0, 100),
	number(WeightBudget, "Best Match", "Budget fit weight (%)", 20, 0, 100),
	number(WeightFreshness, "Best Match", "Freshness weight (%)", 15, 0, 100),
	number(WeightQuality, "Best Match", "Listing quality weight (%)", 10, 0, 100),

	number(SignalMinViewers, "Honest signals", "Minimum viewers before showing", 5, 1, 1000),
	number(SignalMinSaves, "Honest signals", "Minimum saves before showing", 3, 1, 1000),

	textDef(MaintenanceMessage, "App", "Maintenance banner", ""),
	textDef(MinAppVersion, "App", "Minimum app version", ""),
	toggle(ForceUpdate, "App", "Force update below the minimum version", false),

	textDef(GrievanceName, "Support", "Grievance officer name", ""),
	textDef(GrievanceEmail, "Support", "Grievance officer email", ""),
	textDef(SupportEmail, "Support", "Support email", "support@bricksmela.com"),

	number(RateSearch, "Rate limits", "Searches and counts per minute", 120, 10, 10000),
	number(RateScrape, "Rate limits", "Listing reads per 5 minutes before scraping protection (per account and device; 5x per network)", 60, 20, 1000),
	number(RateSuggest, "Rate limits", "Suggestions per minute", 600, 10, 10000),
	number(RateDetails, "Rate limits", "Listing details per minute", 60, 5, 10000),
	number(RateShowNumber, "Rate limits", "'Show number' per minute", 10, 1, 1000),
	number(RateTag, "Rate limits", "Tags per minute", 5, 1, 1000),
	number(RateUploads, "Rate limits", "Photo upload URLs per minute", 30, 1, 1000),
	number(RateWrites, "Rate limits", "Listing writes per minute", 60, 1, 1000),
	number(RateReviewsDay, "Rate limits", "Reviews per day", 10, 1, 1000),
	number(RateReportsDay, "Rate limits", "Reports per day", 20, 1, 1000),
	number(RateTicketsDay, "Rate limits", "Support tickets per day", 10, 1, 1000),
	number(RateEmailOTPHour, "Rate limits", "Email codes per hour per email", 5, 1, 100),
	number(RateSignInFails, "Rate limits", "Failed sign-ins before a 15-minute lock", 10, 3, 100),
}, textTemplateDefs()...)

// NoticeTypes are the notification types that can also go by WhatsApp or SMS
// (same list as the app's notification settings).
var NoticeTypes = []string{"leads", "listingStatus", "plan", "availability", "reviews", "savedSearch", "support", "refunds"}

// TextTemplate is the setting holding the approved template for a type on a
// channel ("whatsapp" or "sms"); empty means that type is not sent there.
func TextTemplate(channel, noticeType string) string {
	return "textTemplates." + channel + "." + noticeType
}

func textTemplateDefs() []Def {
	var out []Def
	for _, ch := range []struct{ key, group, what string }{
		{"whatsapp", "WhatsApp templates", "WhatsApp template name"},
		{"sms", "SMS templates", "DLT template ID"},
	} {
		for _, t := range NoticeTypes {
			out = append(out, Def{Key: TextTemplate(ch.key, t), Group: ch.group, Label: ch.what + " - " + t, Kind: Text,
				Default:     "",
				Description: "Approved template with one variable for the message text; empty: not sent."})
		}
	}
	return out
}

var byKey = func() map[string]Def {
	m := make(map[string]Def, len(Defs))
	for _, d := range Defs {
		if _, dup := m[d.Key]; dup {
			panic("settings: duplicate key " + d.Key)
		}
		m[d.Key] = d
	}
	return m
}()

// Lookup returns the definition of key.
func Lookup(key string) (Def, bool) {
	d, ok := byKey[key]
	return d, ok
}

// Snapshot is an immutable set of current values.
type Snapshot struct {
	values  map[string]any
	Updated time.Time
}

func (s *Snapshot) value(key string) any {
	if v, ok := s.values[key]; ok {
		return v
	}
	d, ok := byKey[key]
	if !ok {
		panic("settings: unknown key " + key)
	}
	return d.Default
}

// Bool returns the current value of a switch, or its default when it was
// never changed. An unknown key panics: keys are constants of this package.
func (s *Snapshot) Bool(key string) bool {
	b, _ := s.value(key).(bool)
	return b
}

// Int returns the current value of a number setting; see Bool.
func (s *Snapshot) Int(key string) int {
	n, _ := s.value(key).(int)
	return n
}

// String returns the current value of a text setting; see Bool.
func (s *Snapshot) String(key string) string {
	v, _ := s.value(key).(string)
	return v
}

// Value is the typed current value (for the admin list).
func (s *Snapshot) Value(key string) any { return s.value(key) }

// Validate checks a proposed value against the definition and returns it in
// its canonical Go type.
func Validate(key string, raw any) (any, error) {
	d, ok := byKey[key]
	if !ok {
		return nil, errors.New("unknown setting")
	}
	switch d.Kind {
	case Toggle:
		b, ok := raw.(bool)
		if !ok {
			return nil, errors.New("must be on or off")
		}
		return b, nil
	case Number:
		var n int
		switch v := raw.(type) {
		case float64:
			if v != float64(int(v)) {
				return nil, errors.New("must be a whole number")
			}
			n = int(v)
		case int:
			n = v
		case json.Number:
			i, err := v.Int64()
			if err != nil {
				return nil, errors.New("must be a whole number")
			}
			n = int(i)
		default:
			return nil, errors.New("must be a number")
		}
		if n < d.Min || n > d.Max {
			return nil, fmt.Errorf("must be between %d and %d", d.Min, d.Max)
		}
		return n, nil
	case Choice:
		s, ok := raw.(string)
		if !ok || !slices.Contains(d.Options, s) {
			return nil, errors.New("is not one of the choices")
		}
		return s, nil
	case Text:
		s, ok := raw.(string)
		if !ok || len(s) > 500 {
			return nil, errors.New("must be text of at most 500 characters")
		}
		return s, nil
	}
	return nil, errors.New("unknown kind")
}

// Store loads settings from the database and keeps the current snapshot.
type Store struct {
	pool *pgxpool.Pool
	cur  atomic.Pointer[Snapshot]
}

// NewStore returns a Store whose snapshot holds the defaults; Load reads the
// saved values.
func NewStore(pool *pgxpool.Pool) *Store {
	s := &Store{pool: pool}
	s.cur.Store(&Snapshot{values: map[string]any{}})
	return s
}

// Get returns the current snapshot (never nil).
func (s *Store) Get() *Snapshot { return s.cur.Load() }

// Load reads every stored value. Values that no longer validate (a bound was
// tightened) fall back to the default rather than breaking requests.
func (s *Store) Load(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT key, value, updated_at FROM admin.settings`)
	if err != nil {
		return err
	}
	defer rows.Close()
	snap := &Snapshot{values: map[string]any{}}
	for rows.Next() {
		var key string
		var raw []byte
		var at time.Time
		if err := rows.Scan(&key, &raw, &at); err != nil {
			return err
		}
		var v any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&v) != nil {
			continue
		}
		if n, ok := v.(json.Number); ok {
			if f, err := n.Float64(); err == nil {
				v = f
			}
		}
		if typed, err := Validate(key, v); err == nil {
			snap.values[key] = typed
		} else if _, known := byKey[key]; known {
			slog.WarnContext(ctx, "setting ignored", "key", key, "err", err)
		}
		if at.After(snap.Updated) {
			snap.Updated = at
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.cur.Store(snap)
	return nil
}

// Watch reloads the snapshot whenever settings change (checked every
// interval with one cheap query) until ctx ends.
func (s *Store) Watch(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			var latest *time.Time
			if err := s.pool.QueryRow(ctx, `SELECT max(updated_at) FROM admin.settings`).Scan(&latest); err != nil {
				continue
			}
			if latest != nil && latest.After(s.Get().Updated) {
				if err := s.Load(ctx); err != nil {
					slog.WarnContext(ctx, "settings reload failed", "err", err)
				}
			}
		}
	}
}

// Save validates and stores a value inside the caller's transaction (so the
// audit entry and the change commit together), then refreshes this
// instance's snapshot. Other instances pick it up within the watch interval.
func (s *Store) Save(ctx context.Context, tx pgx.Tx, key string, raw any, staffID string, now time.Time) (any, error) {
	v, err := Validate(key, raw)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO admin.settings (key, value, updated_at, updated_by) VALUES ($1, $2, $3, $4)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_by = excluded.updated_by`,
		key, b, now, staffID)
	return v, err
}
