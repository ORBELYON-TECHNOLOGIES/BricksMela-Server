// Package core is the set of shared services every module receives. It holds
// no business logic; modules talk to each other through the interfaces they
// export (section 21.2), never by reading each other's tables.
package core

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"bricksmela/backend/internal/analytics"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/breaker"
	"bricksmela/backend/internal/platform/config"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/internal/platform/ratelimit"
	"bricksmela/backend/internal/platform/secure"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/providers/google"
	"bricksmela/backend/internal/providers/kyc"
	"bricksmela/backend/internal/providers/messaging"
	"bricksmela/backend/internal/providers/objectstore"
	"bricksmela/backend/internal/providers/payments"
	"bricksmela/backend/internal/providers/safety"
)

// Deps are the shared services.
type Deps struct {
	Cfg      *config.Config
	Pool     *pgxpool.Pool
	KV       *kv.Store
	Settings *settings.Store
	Tokens   *auth.Tokens
	Cipher   *secure.Cipher
	Jobs     jobs.Inserter
	Objects  objectstore.Store
	// Breakers guard the outside payment and messaging services: one each,
	// no fallback from one service to another.
	Breakers *breaker.Set
	// LocalLimits limits cheap read-only endpoints in process (no Redis
	// round trip): see LimitLocal.
	LocalLimits *ratelimit.Local
	// Recorder buffers view and search counters (written in batches).
	Recorder *analytics.Recorder

	Mail     messaging.Mailer
	WhatsApp messaging.OTPSender
	SMS      messaging.OTPSender
	// Texts send WhatsApp and SMS notification templates (NOTIF-04).
	WhatsAppTexts messaging.TextSender
	SMSTexts      messaging.TextSender
	KYC           kyc.Provider
	Safety        safety.Checker
	Push          messaging.Pusher
	Turnstile     *messaging.Turnstile
	AppCheck      *google.AppCheck
	Google        *google.IDTokens
	// Gateways are the online payment gateways (Cashfree, Razorpay). The
	// one named by BM_PAYMENT_GATEWAY takes new payments; each keeps
	// serving the orders it already holds.
	Gateways *payments.Gateways
	// WhatsAppDocs sends invoices as PDF documents on WhatsApp.
	WhatsAppDocs messaging.DocumentSender
	Play         *payments.Play

	Now func() time.Time
}

// S is the current settings snapshot.
func (d *Deps) S() *settings.Snapshot { return d.Settings.Get() }

// Limit applies a per-account (or per-device) rate limit and a per-IP limit 5
// times higher (section 29.1). Over the limit: RATE_LIMITED with Retry-After.
func (d *Deps) Limit(ctx context.Context, action string, perMinute int) error {
	return d.LimitPeriod(ctx, action, perMinute, time.Minute)
}

// LimitPeriod is Limit over any period.
func (d *Deps) LimitPeriod(ctx context.Context, action string, limit int, period time.Duration) error {
	c := httpx.ClientOf(ctx)
	subject := ""
	if p, ok := auth.From(ctx); ok {
		subject = "u:" + p.UserID
	} else if c.Device != "" {
		subject = "d:" + c.Device
	}
	if subject != "" {
		ok, wait, err := d.KV.Allow(ctx, action+":"+subject, limit, period)
		if err != nil {
			return limitDown(action, err)
		}
		if !ok {
			return apperr.Retry(apperr.RateLimited, wait)
		}
	}
	if c.IP != "" {
		ok, wait, err := d.KV.Allow(ctx, action+":ip:"+c.Network(), limit*5, period)
		if err != nil {
			return limitDown(action, err)
		}
		if !ok {
			return apperr.Retry(apperr.RateLimited, wait)
		}
	}
	return nil
}

// LimitLocal is Limit counted in this process: for cheap, read-only,
// per-keystroke endpoints only (section 29.1 limits, per instance).
func (d *Deps) LimitLocal(ctx context.Context, action string, perMinute int) error {
	if d.LocalLimits == nil {
		return d.Limit(ctx, action, perMinute)
	}
	c := httpx.ClientOf(ctx)
	subject := ""
	if p, ok := auth.From(ctx); ok {
		subject = "u:" + p.UserID
	} else if c.Device != "" {
		subject = "d:" + c.Device
	}
	if subject != "" {
		if ok, wait := d.LocalLimits.Allow(action+":"+subject, perMinute); !ok {
			return apperr.Retry(apperr.RateLimited, wait)
		}
	}
	if c.IP != "" {
		if ok, wait := d.LocalLimits.Allow(action+":ip:"+c.Network(), perMinute*5); !ok {
			return apperr.Retry(apperr.RateLimited, wait)
		}
	}
	return nil
}

// LimitKey limits one explicit key (an email, a number).
func (d *Deps) LimitKey(ctx context.Context, key string, limit int, period time.Duration) error {
	ok, wait, err := d.KV.Allow(ctx, key, limit, period)
	if err != nil {
		return err
	}
	if !ok {
		return apperr.Retry(apperr.RateLimited, wait)
	}
	return nil
}

// RequireIntegrity checks the Firebase App Check token on sensitive
// endpoints: payments, Show number, Tag, posting and OTP requests (AUTH-10).
// Outside production with no App Check project configured, the check is off.
func (d *Deps) RequireIntegrity(ctx context.Context, token string) error {
	if d.AppCheck == nil {
		if d.Cfg.Env == config.Production {
			return apperr.New(apperr.IntegrityFailed)
		}
		return nil
	}
	if err := d.AppCheck.Verify(ctx, token); err != nil {
		return apperr.New(apperr.IntegrityFailed)
	}
	return nil
}

// Feature refuses a request for a feature the Super Admin switched off.
func (d *Deps) Feature(key string) error {
	if !d.S().Bool(key) {
		return apperr.New(apperr.FeatureOff)
	}
	return nil
}

// strictLimits are the actions that must not run uncounted: sign-in, codes,
// account deletion, payments, Show number, Tag and e-KYC. Without Redis they
// are refused with 503 and Retry-After; every other limit lets the request
// through (reads keep working through a Redis outage).
var strictLimits = map[string]bool{
	"signin": true, "staff:signin": true, "staff:totp": true, "staff:password": true, "google": true,
	"otp:email": true, "otp:sms": true, "otp:verify": true, "webdelete": true, "order": true, "promo": true,
	"reveal": true, "tag": true, "kyc:check": true, "kyc:return": true,
}

// limitDown decides a rate limit when Redis cannot be reached.
func limitDown(action string, err error) error {
	if kv.IsDown(err) && !strictLimits[action] {
		return nil
	}
	return err
}
