// Package app wires the modular monolith (section 21.1): shared services,
// modules, the HTTP router for /v1 and /admin/v1, and the worker's jobs.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"bricksmela/backend/internal/admin"
	"bricksmela/backend/internal/analytics"
	"bricksmela/backend/internal/billing"
	"bricksmela/backend/internal/catalog"
	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/engagement"
	"bricksmela/backend/internal/identity"
	"bricksmela/backend/internal/listing"
	"bricksmela/backend/internal/moderation"
	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/breaker"
	"bricksmela/backend/internal/platform/config"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/internal/platform/ratelimit"
	"bricksmela/backend/internal/platform/secure"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/telemetry"
	"bricksmela/backend/internal/providers/google"
	"bricksmela/backend/internal/providers/jwt"
	"bricksmela/backend/internal/providers/kyc"
	"bricksmela/backend/internal/providers/messaging"
	"bricksmela/backend/internal/providers/objectstore"
	"bricksmela/backend/internal/providers/payments"
	"bricksmela/backend/internal/providers/safety"
	"bricksmela/backend/internal/search"
	"bricksmela/backend/internal/support"
)

// App is every module, wired.
type App struct {
	D *core.Deps
	// Metrics are every endpoint's counts and latency (OBS-01).
	Metrics    *telemetry.Metrics
	Locations  *catalog.Locations
	Identity   *identity.Service
	Catalog    *catalog.Service
	Listings   *listing.Service
	Moderation *moderation.Service
	Search     *search.Service
	Engagement *engagement.Service
	Billing    *billing.Service
	Support    *support.Service
	Admin      *admin.Handlers

	playVerifier *jwt.Verifier
	// draining is set when shutdown begins: /readyz then answers "not ready".
	draining atomic.Bool
}

// MigrateJobs applies the job queue's schema.
func MigrateJobs(ctx context.Context, pool *pgxpool.Pool) error { return jobs.Migrate(ctx, pool) }

// Open connects to PostgreSQL and Redis and builds the shared services from
// configuration. inserter is nil for the API (an insert-only job client is
// made) or the worker's client.
func Open(ctx context.Context, cfg *config.Config) (*core.Deps, error) {
	pool, err := db.Open(ctx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		return nil, err
	}
	store, err := kv.Open(ctx, cfg.RedisURL)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return Deps(ctx, cfg, pool, store, time.Now)
}

// Time limits of one call to an outside service.
const (
	PaymentTimeout  = 15 * time.Second
	ProviderTimeout = 10 * time.Second
)

// Deps builds the shared services over an open pool and store.
func Deps(ctx context.Context, cfg *config.Config, pool *pgxpool.Pool, store *kv.Store, now func() time.Time) (*core.Deps, error) {
	tokens, err := auth.NewTokens(cfg.TokenSeed, now)
	if err != nil {
		return nil, err
	}
	cipher, err := secure.NewCipher(cfg.FieldKey, cfg.IndexKey)
	if err != nil {
		return nil, err
	}
	st := settings.NewStore(pool)
	if err := st.Load(ctx); err != nil {
		return nil, err
	}
	inserter, err := jobs.NewInsertOnly(pool)
	if err != nil {
		return nil, err
	}
	// Each outside payment and messaging service has its own circuit
	// breaker: after five failures in a row it is not called for 30 seconds,
	// so requests and jobs fail at once instead of each waiting for the
	// timeout. Nothing is sent to another service instead.
	br := breaker.NewSet(now)
	wa := &messaging.WhatsApp{PhoneNumberID: cfg.WhatsAppPhoneNumberID, Token: cfg.WhatsAppToken, Template: cfg.WhatsAppTemplate, Language: cfg.WhatsAppLanguage,
		Client: br.Client("whatsapp", ProviderTimeout)}
	sms := &messaging.MSG91{AuthKey: cfg.MSG91AuthKey, OTPTemplateID: cfg.MSG91OTPTemplateID, OTPVar: cfg.MSG91OTPVar,
		Client: br.Client("msg91", ProviderTimeout)}
	d := &core.Deps{
		Cfg: cfg, Pool: pool, KV: store, Settings: st, Tokens: tokens, Cipher: cipher, Jobs: inserter, Breakers: br,
		Recorder:    analytics.New(pool),
		LocalLimits: ratelimit.NewLocal(time.Minute, now),
		Objects:     objectstore.NewR2(cfg.R2AccountID, cfg.R2Endpoint, cfg.R2AccessKey, cfg.R2SecretKey),
		Mail: &messaging.ZeptoMail{Token: cfg.ZeptoMailToken, From: cfg.MailFrom, FromName: cfg.MailFromName,
			Endpoint: cfg.MailAPIURL, Client: br.Client("zeptomail", ProviderTimeout)},
		WhatsApp: wa,
		SMS:      sms,
		// Notification templates are named per type in the settings.
		WhatsAppTexts: wa,
		WhatsAppDocs:  wa,
		SMSTexts:      sms,
		KYC: &kyc.Setu{BaseURL: cfg.SetuBaseURL, ClientID: cfg.SetuClientID, ClientSecret: cfg.SetuClientSecret,
			ProductInstanceID: cfg.SetuProductInstanceID},
		Safety: &safety.Service{URL: cfg.SafetyURL},
		Gateways: payments.NewGateways(cfg.PaymentGateway,
			&payments.Razorpay{KeyID: cfg.RazorpayKeyID, KeySecret: cfg.RazorpayKeySecret, WebhookSecret: cfg.RazorpayWebhookSecret,
				Client: br.Client("razorpay", PaymentTimeout)},
			&payments.Cashfree{AppID: cfg.CashfreeAppID, SecretKey: cfg.CashfreeSecretKey, BaseURL: cfg.CashfreeBaseURL,
				Client: br.Client("cashfree", PaymentTimeout)},
		),
		Play: &payments.Play{PackageName: cfg.PlayPackageName, Client: br.Client("googleplay", PaymentTimeout)},
		Now:  now,
	}
	if cfg.TurnstileSecret != "" {
		d.Turnstile = &messaging.Turnstile{Secret: cfg.TurnstileSecret}
	}
	if cfg.AppCheckProjectNumber != "" {
		d.AppCheck = google.NewAppCheck(cfg.AppCheckProjectNumber, nil)
	}
	if len(cfg.GoogleClientIDs) > 0 {
		d.Google = google.NewIDTokens(cfg.GoogleClientIDs, nil)
	}
	push := &messaging.FCM{ProjectID: cfg.FCMProjectID, Client: br.Client("fcm", ProviderTimeout)}
	if len(cfg.GoogleServiceAccount) > 0 {
		ts, err := google.TokenSource(ctx, cfg.GoogleServiceAccount,
			"https://www.googleapis.com/auth/firebase.messaging", "https://www.googleapis.com/auth/androidpublisher")
		if err != nil {
			return nil, err
		}
		push.Tokens, d.Play.Tokens = ts, ts
	}
	d.Push = push
	return d, nil
}

// New wires every module over the shared services.
func New(ctx context.Context, d *core.Deps) (*App, error) {
	loc := catalog.NewLocations(d.Pool)
	if err := loc.Load(ctx); err != nil {
		return nil, err
	}
	// AUTH-02: the operator's password list loads now; a bad file stops the
	// server rather than silently weakening the check.
	if n, err := identity.LoadDenylist(d.Cfg.PasswordDenylistFile); err != nil {
		return nil, err
	} else if n > 0 {
		slog.Info("password list loaded", "entries", n)
	}
	a := &App{D: d, Locations: loc, Metrics: telemetry.NewMetrics()}
	// The database role this process works as (migration 00020): it should
	// be the one that owns nothing. Running as the owner still works, so it
	// is reported, loudly in production, rather than refused.
	role, privileged, err := db.Privileged(ctx, d.Pool)
	if err != nil {
		return nil, err
	}
	if privileged && d.Cfg.Env == config.Production {
		slog.Warn("the database role can change the schema: connect as "+db.AppRole+" (deploy/OPERATIONS.md, section 1)", "role", role)
	}
	a.Metrics.Gauge("bm_db_role_privileged", "1 when this process's database role is a superuser or owns tables; it should be "+db.AppRole+".",
		func() (float64, bool) {
			if privileged {
				return 1, true
			}
			return 0, true
		})
	// What is running: the version the binary was built as.
	a.Metrics.Labelled("bm_build_info", "The version this binary was built as.", "gauge", "version",
		func() map[string]float64 { return map[string]float64{config.BuildVersion(): 1} })
	// DR-01: the alert on WAL archiving reads this at each scrape.
	a.Metrics.Gauge("bm_postgres_wal_archive_age_seconds", "Seconds since PostgreSQL last archived WAL (-1: never).",
		func() (float64, bool) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var age *float64
			if err := d.Pool.QueryRow(ctx, `SELECT extract(epoch FROM now() - last_archived_time)::float8 FROM pg_stat_archiver`).Scan(&age); err != nil {
				return 0, false
			}
			if age == nil {
				return -1, true
			}
			return *age, true
		})
	a.gauges()
	// Every accepted send of a paid provider is counted (COST-01).
	d.Recorder.Count(analytics.Providers{Mail: &d.Mail, WhatsApp: &d.WhatsApp, SMS: &d.SMS, WhatsAppTexts: &d.WhatsAppTexts,
		WhatsAppDocs: &d.WhatsAppDocs, SMSTexts: &d.SMSTexts, Push: &d.Push, KYC: &d.KYC}, d.Now)
	ent := billing.NewEntitlements(d.Now)
	a.Identity = identity.New(d)
	a.Catalog = catalog.New(d, loc)
	a.Search = search.New(d, loc)
	a.Listings = listing.New(d, a.Identity, ent, loc)
	a.Moderation = moderation.New(d, a.Listings, loc)
	a.Engagement = engagement.New(d, a.Identity, ent, a.Listings, a.Search)
	a.Billing = billing.New(d, a.Identity, ent)
	a.Billing.Counts = billing.NewCounts(a.Metrics)
	a.Billing.Hooks = billing.PublisherHooks{
		Ended:    a.Listings.PublisherPlanEnded,
		Restored: a.Listings.PublisherPlanRestored,
		HasLive:  a.Listings.HasLive,
	}
	a.Moderation.RefundCheck = a.Billing.RefundCheck
	a.Support = support.New(d, a.Identity)
	a.Admin = admin.New(d, a.Identity, a.Listings, a.Moderation, a.Billing, a.Support, a.Engagement, a.Search)
	a.playVerifier = jwt.NewVerifier("https://www.googleapis.com/oauth2/v3/certs", nil, nil)
	return a, nil
}

// Watch keeps settings and the location dictionary fresh until ctx ends.
func (a *App) Watch(ctx context.Context) {
	go a.D.Settings.Watch(ctx, 3*time.Second)
	go a.Locations.Watch(ctx, 10*time.Second)
	go a.D.Recorder.Run(ctx, 2*time.Second)
}

// Close writes buffered counters before the program stops.
func (a *App) Close(ctx context.Context) { a.D.Recorder.Flush(ctx) }

// Drain marks the instance as stopping: /readyz answers 503 from now on, so
// a balancer or deploy script that asks stops choosing it. Requests are
// still served.
func (a *App) Drain() { a.draining.Store(true) }

// Serve answers requests on ln until ctx ends, then stops in order:
// readiness says "not ready" at once; the listener stays open for drain, so
// whoever polls /readyz can stop sending new requests; then the listener
// closes and requests in flight get up to grace to finish.
func (a *App) Serve(ctx context.Context, srv *http.Server, ln net.Listener, drain, grace time.Duration) error {
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	a.Drain()
	if drain > 0 {
		t := time.NewTimer(drain)
		select {
		case err := <-errc:
			t.Stop()
			return err
		case <-t.C:
		}
	}
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	return srv.Shutdown(stop)
}

// Handler is the HTTP API.
func (a *App) Handler() http.Handler {
	d := a.D
	r := chi.NewRouter()
	r.Use(httpx.Middleware(d.Cfg.TrustCloudflare, 10*time.Second))
	r.Use(telemetry.Middleware(a.Metrics))
	r.Use(a.count)
	r.Use(cors(d.Cfg.CORSOrigins))
	r.NotFound(httpx.H(func(http.ResponseWriter, *http.Request) error { return apperr.New(apperr.NotFound) }))
	r.MethodNotAllowed(httpx.H(func(http.ResponseWriter, *http.Request) error {
		return apperr.Msg(apperr.BadRequest, "This method is not allowed here.")
	}))
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	// Ready to serve: the database answers. Redis is a cache and limiter the
	// API works without (degraded mode), so it is reported, not required.
	r.Get("/readyz", httpx.H(func(w http.ResponseWriter, r *http.Request) error {
		if a.draining.Load() {
			return apperr.Msg(apperr.Unavailable, "This instance is stopping.")
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := d.Pool.Ping(ctx); err != nil {
			return apperr.New(apperr.Unavailable)
		}
		if err := d.KV.Ping(ctx); err != nil {
			w.Header().Set("X-Degraded", "redis")
		}
		return httpx.NoContent(w)
	}))
	// One cap for the app and staff APIs together (health checks stay outside).
	// The cap bounds the queue in front of the database pool (4 connections
	// per CPU): 64 requests per CPU is at most about 100 ms of queued work,
	// high enough that a passing burst is never refused.
	inflight := d.Cfg.MaxInFlight
	if inflight <= 0 {
		inflight = 64 * runtime.GOMAXPROCS(0)
	}
	admit := httpx.Admission(inflight, 25*time.Millisecond)
	r.Route("/v1", func(v chi.Router) {
		v.Use(admit)
		v.Use(auth.Middleware(d.Tokens, auth.AudienceApp, d.KV, a.Identity.CheckPrincipal, a.Identity.SessionRevoked))
		a.Identity.Mount(v)
		a.Catalog.Mount(v)
		a.Search.Mount(v)
		a.Listings.Mount(v)
		a.Engagement.Mount(v)
		a.Billing.Mount(v, a.playVerifier)
		a.Support.Mount(v)
	})
	r.Route("/admin/v1", func(v chi.Router) {
		v.Use(admit)
		// Staff sessions are checked in the database on every request (CheckPrincipal).
		v.Use(auth.Middleware(d.Tokens, auth.AudienceStaff, d.KV, a.Admin.CheckPrincipal, func(context.Context, string) (bool, error) {
			return false, nil
		}))
		a.Admin.Mount(v)
	})
	return r
}

// count feeds the admin dashboard's error rate (this instance).
func (a *App) count(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		a.Admin.Requests.Add(1)
		if sw.status >= 500 {
			a.Admin.Failures.Add(1)
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// cors allows the website and the admin web panel (configured origins only)
// to call the API from a browser; the apps do not need it.
func cors(origins []string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin != "" && slices.Contains(origins, origin) {
				h := w.Header()
				h.Set("Access-Control-Allow-Origin", origin)
				h.Add("Vary", "Origin")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Idempotency-Key, X-Client-Version, X-Device-Id, X-Request-Id, X-Firebase-AppCheck")
				h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, PUT, DELETE")
				h.Set("Access-Control-Max-Age", "600")
				if r.Method == http.MethodOptions {
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Worker

// Runner works one job from its stored arguments (used by the worker and,
// step by step, by tests).
type Runner func(ctx context.Context, args []byte) error

// add registers a worker with River and as a Runner for its kind.
func add[T river.JobArgs](ws *river.Workers, runners map[string]Runner, w river.Worker[T]) {
	river.AddWorker(ws, w)
	var zero T
	runners[zero.Kind()] = func(ctx context.Context, raw []byte) error {
		var args T
		if err := json.Unmarshal(raw, &args); err != nil {
			return err
		}
		return w.Work(ctx, &river.Job[T]{JobRow: &rivertype.JobRow{}, Args: args})
	}
}

// Workers registers every background job and the schedule of periodic ones.
func (a *App) Workers() (*river.Workers, []*river.PeriodicJob, map[string]Runner) {
	w := river.NewWorkers()
	r := map[string]Runner{}
	add(w, r, &notify.PushWorker{D: a.D})
	add(w, r, &notify.EmailWorker{D: a.D})
	add(w, r, &notify.TextWorker{D: a.D})
	add(w, r, &listing.PhotoWorker{S: a.Listings})
	add(w, r, &listing.CoverWorker{S: a.Listings})
	add(w, r, &listing.PhotoSafetyWorker{S: a.Listings})
	add(w, r, &listing.CleanupWorker{S: a.Listings})
	add(w, r, &listing.AvailabilityWorker{S: a.Listings})
	add(w, r, &listing.RetentionWorker{S: a.Listings})
	add(w, r, &listing.OrphanPhotoWorker{S: a.Listings})
	add(w, r, &listing.RelocateWorker{S: a.Listings})
	add(w, r, &moderation.AutoLiveWorker{S: a.Moderation})
	add(w, r, &search.AlertWorker{S: a.Search})
	add(w, r, &search.WarmWorker{S: a.Search})
	add(w, r, &billing.ExpireWorker{S: a.Billing})
	add(w, r, &billing.RemindWorker{S: a.Billing})
	add(w, r, &billing.ReconcileWorker{S: a.Billing})
	add(w, r, &billing.DuplicateRefundWorker{S: a.Billing})
	add(w, r, &billing.CancelSubscriptionWorker{S: a.Billing})
	add(w, r, &billing.PlayAcknowledgeWorker{S: a.Billing})
	add(w, r, &billing.InvoiceSendWorker{S: a.Billing})
	add(w, r, &support.ExportWorker{S: a.Support})
	add(w, r, &admin.SanctionExpiryWorker{H: a.Admin})
	add(w, r, &admin.ChallengeCleanupWorker{H: a.Admin})
	add(w, r, &PurgeWorker{D: a.D})
	add(w, r, &HousekeepingWorker{D: a.D})

	every := func(d time.Duration, args river.JobArgs) *river.PeriodicJob {
		return river.NewPeriodicJob(river.PeriodicInterval(d), func() (river.JobArgs, *river.InsertOpts) { return args, nil },
			&river.PeriodicJobOpts{RunOnStart: true})
	}
	periodic := []*river.PeriodicJob{
		every(time.Minute, billing.ExpireArgs{}),
		every(time.Minute, search.WarmArgs{}),
		every(10*time.Minute, billing.ReconcileArgs{}),
		every(24*time.Hour, billing.RemindArgs{}),
		every(time.Hour, listing.AvailabilityArgs{}),
		every(24*time.Hour, listing.RetentionArgs{}),
		every(5*time.Minute, admin.SanctionExpiryArgs{}),
		every(time.Hour, admin.ChallengeCleanupArgs{}),
		every(24*time.Hour, PurgeArgs{}),
		every(time.Hour, HousekeepingArgs{}),
	}
	return w, periodic, r
}

// PurgeArgs removes or anonymises personal data of accounts deleted more than
// 30 days ago; legal records (invoices, signed declarations) are kept
// privately (PRIV-05).
type PurgeArgs struct{}

func (PurgeArgs) Kind() string                 { return "privacy.purge" }
func (PurgeArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.QueueDefault} }

// PurgeWorker runs PurgeArgs jobs.
type PurgeWorker struct {
	river.WorkerDefaults[PurgeArgs]
	D *core.Deps
}

// SessionKeepDays is how long an ended app session and a used refresh token
// are kept; StaffSessionKeepDays is the same for staff sessions, kept longer
// for security reviews.
const (
	SessionKeepDays      = 30
	StaffSessionKeepDays = 90
)

func (w *PurgeWorker) Work(ctx context.Context, _ *river.Job[PurgeArgs]) error {
	return db.Tx(ctx, w.D.Pool, func(tx pgx.Tx) error {
		// Scraping flags are kept 90 days after the last block (ACCESS-04).
		if _, err := tx.Exec(ctx, `DELETE FROM admin.abuse_flags WHERE last_at < $1`, w.D.Now().AddDate(0, 0, -90)); err != nil {
			return err
		}
		yearAgo := w.D.Now().AddDate(-1, 0, 0)
		for _, q := range []string{
			// PRIV-06: a lead (the tenant's name, shared number and message)
			// goes once the Tag is withdrawn, and 12 months after the Tag.
			`DELETE FROM engagement.leads WHERE withdrawn_at IS NOT NULL OR created_at < $1`,
			// PRIV-04: pseudonymous viewer and Show number records, 12 months.
			`DELETE FROM engagement.number_reveals WHERE revealed_at < $1`,
			`DELETE FROM analytics.daily_viewers WHERE day < $1::date`,
		} {
			if _, err := tx.Exec(ctx, q, yearAgo); err != nil {
				return err
			}
		}
		// Sessions that ended (expired or were signed out) go after
		// SessionKeepDays, with their refresh tokens (cascade) and the
		// device's push token; staff sessions after StaffSessionKeepDays. A
		// session still in use keeps the refresh tokens it used in the last
		// SessionKeepDays: enough to recognise a replayed one (AUTH-05).
		ended := w.D.Now().AddDate(0, 0, -SessionKeepDays)
		for _, q := range []string{
			`DELETE FROM profile.devices WHERE session_id IN (SELECT id FROM identity.sessions WHERE expires_at < $1 OR revoked_at < $1)`,
			`DELETE FROM identity.sessions WHERE expires_at < $1 OR revoked_at < $1`,
			`DELETE FROM identity.refresh_tokens WHERE used_at < $1`,
		} {
			if _, err := tx.Exec(ctx, q, ended); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM admin.staff_sessions WHERE expires_at < $1 OR revoked_at < $1`,
			w.D.Now().AddDate(0, 0, -StaffSessionKeepDays)); err != nil {
			return err
		}
		cutoff := w.D.Now().AddDate(0, 0, -30)
		rows, err := tx.Query(ctx, `SELECT id::text FROM identity.users WHERE status = 'deleted' AND deleted_at < $1
			AND email NOT LIKE 'deleted+%' LIMIT 1000`, cutoff)
		if err != nil {
			return err
		}
		list, err := db.Strings(rows)
		if err != nil {
			return err
		}
		for _, id := range list {
			for _, q := range []string{
				`UPDATE identity.users SET email = 'deleted+' || id::text || '@invalid', full_name = 'Deleted user', password_hash = NULL,
					google_sub = NULL, promo_consent_at = NULL WHERE id = $1`,
				`DELETE FROM identity.numbers WHERE user_id = $1`,
				`DELETE FROM identity.calling_numbers WHERE user_id = $1`,
				`DELETE FROM identity.kyc WHERE user_id = $1`,
				`DELETE FROM profile.devices WHERE user_id = $1`,
				`DELETE FROM profile.notification_prefs WHERE user_id = $1`,
				`UPDATE engagement.leads SET display_name = 'Deleted user', message = '', number_enc = '\x00', call_number_enc = NULL WHERE tenant_id = $1`,
				`DELETE FROM support.messages WHERE ticket_id IN (SELECT id FROM support.tickets WHERE user_id = $1)`,
				`DELETE FROM support.tickets WHERE user_id = $1`,
			} {
				if _, err := tx.Exec(ctx, q, id); err != nil {
					return err
				}
			}
		}
		if len(list) > 0 {
			slog.InfoContext(ctx, "deleted accounts anonymised", "count", len(list))
		}
		return nil
	})
}

// HousekeepingArgs runs the hourly checks: resolved support tickets close 7
// days after they were resolved (SUP-01), and listings waiting in the
// moderation queue past the red mark alert the Super Admins once (MOD-03).
type HousekeepingArgs struct{}

func (HousekeepingArgs) Kind() string { return "ops.housekeeping" }
func (HousekeepingArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueDefault}
}

// HousekeepingWorker runs HousekeepingArgs jobs.
type HousekeepingWorker struct {
	river.WorkerDefaults[HousekeepingArgs]
	D *core.Deps
}

// TicketCloseAfter is how long a resolved ticket can still be reopened.
const TicketCloseAfter = 7 * 24 * time.Hour

func (w *HousekeepingWorker) Work(ctx context.Context, _ *river.Job[HousekeepingArgs]) error {
	now := w.D.Now()
	if _, err := w.D.Pool.Exec(ctx, `UPDATE support.tickets SET status = 'closed', updated_at = $2
		WHERE status = 'resolved' AND resolved_at < $1`, now.Add(-TicketCloseAfter), now); err != nil {
		return err
	}
	red := time.Duration(w.D.S().Int(settings.QueueRedHours)) * time.Hour
	return db.Tx(ctx, w.D.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE moderation.queue q SET red_alerted_at = $2
			FROM listing.listings l WHERE l.id = q.listing_id AND l.status = 'pendingReview'
				AND q.submitted_at < $1 AND q.red_alerted_at IS NULL
			RETURNING l.name, q.submitted_at`, now.Add(-red), now)
		if err != nil {
			return err
		}
		var names []string
		oldest := now
		for rows.Next() {
			var name string
			var at time.Time
			if err := rows.Scan(&name, &at); err != nil {
				rows.Close()
				return err
			}
			names = append(names, name)
			if at.Before(oldest) {
				oldest = at
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil || len(names) == 0 {
			return err
		}
		slices.Sort(names)
		list := names
		if len(list) > 20 {
			list = list[:20]
		}
		hours := int(now.Sub(oldest).Hours())
		text := fmt.Sprintf("Hello,\n\n%d listing(s) have waited in the moderation queue for more than %d hours (the oldest for %d hours):\n\n- %s\n\nPlease decide them in BricksMela Admin > Moderation.",
			len(names), int(red.Hours()), hours, strings.Join(list, "\n- "))
		if len(names) > len(list) {
			text += fmt.Sprintf("\n\n(and %d more)", len(names)-len(list))
		}
		supers, err := tx.Query(ctx, `SELECT email, name FROM admin.staff WHERE is_super_admin AND NOT disabled ORDER BY created_at`)
		if err != nil {
			return err
		}
		var to [][2]string
		for supers.Next() {
			var email, name string
			if err := supers.Scan(&email, &name); err != nil {
				supers.Close()
				return err
			}
			to = append(to, [2]string{email, name})
		}
		supers.Close()
		if err := supers.Err(); err != nil {
			return err
		}
		for _, s := range to {
			if err := notify.EmailTx(ctx, w.D, tx, notify.EmailArgs{To: s[0], Name: s[1],
				Subject: fmt.Sprintf("Moderation queue: %d listing(s) past %d hours", len(names), int(red.Hours())), Text: text}); err != nil {
				return err
			}
		}
		return nil
	})
}
