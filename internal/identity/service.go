// Package identity is accounts and sign-in (AUTH): email codes, email and
// password, Google, sessions with rotating refresh tokens, WhatsApp number
// verification, profile, email change, legal acceptance and account deletion.
package identity

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/secure"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
)

type Service struct {
	d *core.Deps

	mu       sync.Mutex
	status   map[string]cachedStatus
	closures []ClosureHook
}

type cachedStatus struct {
	status string
	at     time.Time
}

func New(d *core.Deps) *Service { return &Service{d: d, status: map[string]cachedStatus{}} }

func htmlEmail(text string) string { return notify.HTML(text) }

// User is the account as the app sees it (bm_api userFromJson).
type User struct {
	ID                  string     `json:"id"`
	Role                string     `json:"role"`
	Email               string     `json:"email"`
	FullName            string     `json:"fullName"`
	CreatedAt           time.Time  `json:"createdAt"`
	Status              string     `json:"status"`
	WhatsAppNumber      *string    `json:"whatsappNumber"`
	WhatsAppVerified    bool       `json:"whatsappVerified"`
	CallingNumber       *string    `json:"callingNumber"`
	IDVerified          bool       `json:"idVerified"` // e-KYC (MOD-05)
	PromoConsent        bool       `json:"promoConsent"`
	HasPassword         bool       `json:"hasPassword"`
	SuspensionReason    *string    `json:"suspensionReason"`
	SuspendedUntil      *time.Time `json:"suspendedUntil"`
	PendingLegalVersion *int       `json:"pendingLegalVersion"`
}

// Load reads a user for the app.
func (s *Service) Load(ctx context.Context, q db.Querier, id string) (*User, error) {
	u := &User{}
	var promo *time.Time
	var pw *string
	var accepted int
	var numberEnc, callEnc []byte
	err := q.QueryRow(ctx, `SELECT u.id, u.role, u.email, u.full_name, u.created_at, u.status, u.promo_consent_at,
			u.password_hash, u.suspension_reason, u.suspended_until, u.accepted_terms_version, n.number_enc, c.number_enc,
			EXISTS (SELECT 1 FROM identity.kyc k WHERE k.user_id = u.id AND k.status = 'verified')
		FROM identity.users u LEFT JOIN identity.numbers n ON n.user_id = u.id
		LEFT JOIN identity.calling_numbers c ON c.user_id = u.id
		WHERE u.id = $1 AND u.status <> 'deleted'`, id).
		Scan(&u.ID, &u.Role, &u.Email, &u.FullName, &u.CreatedAt, &u.Status, &promo, &pw,
			&u.SuspensionReason, &u.SuspendedUntil, &accepted, &numberEnc, &callEnc, &u.IDVerified)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.Unauthorized)
	}
	if err != nil {
		return nil, err
	}
	u.PromoConsent = promo != nil
	u.HasPassword = pw != nil && *pw != ""
	if numberEnc != nil {
		if n, err := s.d.Cipher.Open(numberEnc, "phone:"+u.ID); err == nil {
			u.WhatsAppNumber, u.WhatsAppVerified = &n, true
		}
	}
	if callEnc != nil {
		if n, err := s.d.Cipher.Open(callEnc, "call:"+u.ID); err == nil {
			u.CallingNumber = &n
		}
	}
	if u.Status != "suspended" {
		u.SuspensionReason, u.SuspendedUntil = nil, nil
	}
	// A material change to the terms needs fresh acceptance (section 15).
	var latest *int
	if err := q.QueryRow(ctx, `SELECT max(version) FROM content.legal_documents WHERE type = 'terms' AND material`).Scan(&latest); err != nil {
		return nil, err
	}
	if latest != nil && *latest > accepted {
		u.PendingLegalVersion = latest
	}
	return u, nil
}

// Status is the account status for every authenticated request, cached for
// a few seconds; sanctions also revoke sessions, so the cache never extends
// access beyond an access token's life.
func (s *Service) Status(ctx context.Context, userID string) (string, error) {
	now := s.d.Now()
	s.mu.Lock()
	c, ok := s.status[userID]
	s.mu.Unlock()
	if ok && now.Sub(c.at) < 5*time.Second {
		return c.status, nil
	}
	var status string
	var until *time.Time
	err := s.d.Pool.QueryRow(ctx, `SELECT status, suspended_until FROM identity.users WHERE id = $1`, userID).Scan(&status, &until)
	if errors.Is(err, pgx.ErrNoRows) {
		status = "deleted"
	} else if err != nil {
		return "", err
	}
	// A timed suspension ends by itself (section 3.5).
	if status == "suspended" && until != nil && !until.After(now) {
		status = "active"
	}
	s.mu.Lock()
	if len(s.status) > 100_000 {
		s.status = map[string]cachedStatus{}
	}
	s.status[userID] = cachedStatus{status: status, at: now}
	s.mu.Unlock()
	return status, nil
}

// Forget drops a cached status (after a sanction on this instance).
func (s *Service) Forget(userID string) {
	s.mu.Lock()
	delete(s.status, userID)
	s.mu.Unlock()
}

// CheckPrincipal is the auth middleware's status check: banned and deleted
// accounts are signed out; suspended accounts may sign in and browse.
func (s *Service) CheckPrincipal(ctx context.Context, p auth.Principal) error {
	st, err := s.Status(ctx, p.UserID)
	if err != nil {
		return err
	}
	if st == "banned" || st == "deleted" {
		return apperr.New(apperr.Unauthorized)
	}
	return nil
}

// RequireActive refuses suspended accounts for posting, Tag, Show number and
// payments (section 3.5).
func (s *Service) RequireActive(ctx context.Context, userID string) error {
	st, err := s.Status(ctx, userID)
	if err != nil {
		return err
	}
	if st != "active" {
		return apperr.New(apperr.AccountSuspended)
	}
	return nil
}

// ---------------------------------------------------------------- sessions

// Tokens is a sign-in result.
type Tokens struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
}

// startSession opens a device session inside tx. Signing in on one device
// more than allowed signs out the oldest (BR-36), with a notice.
func (s *Service) startSession(ctx context.Context, tx pgx.Tx, userID, role string) (Tokens, error) {
	now := s.d.Now()
	limit := s.d.S().Int(settings.MaxDevices)
	rows, err := tx.Query(ctx, `SELECT id FROM identity.sessions
		WHERE user_id = $1 AND revoked_at IS NULL AND expires_at > $2 ORDER BY created_at`, userID, now)
	if err != nil {
		return Tokens{}, err
	}
	var live []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return Tokens{}, err
		}
		live = append(live, id)
	}
	rows.Close()
	for len(live) >= limit {
		if err := s.revokeSession(ctx, tx, live[0], "deviceLimit"); err != nil {
			return Tokens{}, err
		}
		if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: userID, Title: "Signed out on another device",
			Body: "You signed in on a new device, so your oldest device was signed out."}); err != nil {
			return Tokens{}, err
		}
		live = live[1:]
	}
	sid := ids.New()
	label := httpxDevice(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO identity.sessions (id, user_id, device_label, created_at, last_used_at, expires_at)
		VALUES ($1, $2, $3, $4, $4, $5)`, sid, userID, label, now, now.Add(s.d.Cfg.RefreshTokenTTL)); err != nil {
		return Tokens{}, err
	}
	return s.newTokens(ctx, tx, sid, userID, role)
}

func (s *Service) newTokens(ctx context.Context, tx pgx.Tx, sid, userID, role string) (Tokens, error) {
	refresh := secure.Token(32)
	if _, err := tx.Exec(ctx, `INSERT INTO identity.refresh_tokens (token_hash, session_id, created_at) VALUES ($1, $2, $3)`,
		secure.TokenHash(refresh), sid, s.d.Now()); err != nil {
		return Tokens{}, err
	}
	access := s.d.Tokens.Issue(auth.Principal{UserID: userID, SessionID: sid, Role: role, Audience: auth.AudienceApp},
		s.d.Cfg.AccessTokenTTL)
	return Tokens{AccessToken: access, RefreshToken: refresh}, nil
}

func (s *Service) revokeSession(ctx context.Context, tx pgx.Tx, sid, reason string) error {
	if _, err := tx.Exec(ctx, `UPDATE identity.sessions SET revoked_at = $2, revoke_reason = $3 WHERE id = $1 AND revoked_at IS NULL`,
		sid, s.d.Now(), reason); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM profile.devices WHERE session_id = $1`, sid); err != nil {
		return err
	}
	// Access tokens already issued stop working at once.
	return s.d.KV.Deny(ctx, sid, s.d.Cfg.AccessTokenTTL+time.Minute)
}

// RevokeAll signs a user out everywhere, except keep (may be empty).
func (s *Service) RevokeAll(ctx context.Context, tx pgx.Tx, userID, keep, reason string) error {
	rows, err := tx.Query(ctx, `SELECT id FROM identity.sessions WHERE user_id = $1 AND revoked_at IS NULL AND id <> coalesce(nullif($2, '')::uuid, '00000000-0000-0000-0000-000000000000')`,
		userID, keep)
	if err != nil {
		return err
	}
	var sids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		sids = append(sids, id)
	}
	rows.Close()
	for _, sid := range sids {
		if err := s.revokeSession(ctx, tx, sid, reason); err != nil {
			return err
		}
	}
	return nil
}

// Refresh rotates a refresh token. A token presented twice (stolen or
// replayed) revokes its session (AUTH-05).
func (s *Service) Refresh(ctx context.Context, refresh string) (Tokens, error) {
	if refresh == "" || len(refresh) > 128 {
		return Tokens{}, apperr.New(apperr.Unauthorized)
	}
	var out Tokens
	reused := false
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		now := s.d.Now()
		var sid, userID, role, status string
		var used *time.Time
		var revoked *time.Time
		var expires time.Time
		err := tx.QueryRow(ctx, `SELECT t.session_id, t.used_at, s.user_id, s.revoked_at, s.expires_at, u.role, u.status
			FROM identity.refresh_tokens t
			JOIN identity.sessions s ON s.id = t.session_id
			JOIN identity.users u ON u.id = s.user_id
			WHERE t.token_hash = $1 FOR UPDATE OF t, s`, secure.TokenHash(refresh)).
			Scan(&sid, &used, &userID, &revoked, &expires, &role, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.Unauthorized)
		}
		if err != nil {
			return err
		}
		if revoked != nil || !expires.After(now) || status == "banned" || status == "deleted" {
			return apperr.New(apperr.Unauthorized)
		}
		if used != nil {
			reused = true
			return s.revokeSession(ctx, tx, sid, "refreshReuse")
		}
		if _, err := tx.Exec(ctx, `UPDATE identity.refresh_tokens SET used_at = $2 WHERE token_hash = $1`, secure.TokenHash(refresh), now); err != nil {
			return err
		}
		// 30 days per device from the last use: an active device stays signed in.
		if _, err := tx.Exec(ctx, `UPDATE identity.sessions SET last_used_at = $2, expires_at = $3 WHERE id = $1`,
			sid, now, now.Add(s.d.Cfg.RefreshTokenTTL)); err != nil {
			return err
		}
		out, err = s.newTokens(ctx, tx, sid, userID, role)
		return err
	})
	if err != nil {
		return Tokens{}, err
	}
	if reused {
		return Tokens{}, apperr.New(apperr.Unauthorized)
	}
	return out, nil
}

// SignOut ends this session, or every session.
func (s *Service) SignOut(ctx context.Context, p auth.Principal, all bool) error {
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		if all {
			return s.RevokeAll(ctx, tx, p.UserID, "", "signOutAll")
		}
		return s.revokeSession(ctx, tx, p.SessionID, "signOut")
	})
}

// ---------------------------------------------------------------- sign-up and sign-in

// SignUp is the sign-up form (bm_api SignUpRequest).
type SignUp struct {
	Role          string  `json:"role"`
	Email         string  `json:"email"`
	FullName      string  `json:"fullName"`
	AgeConfirmed  bool    `json:"ageConfirmed"`
	TermsAccepted bool    `json:"termsAccepted"`
	PromoConsent  bool    `json:"promoConsent"`
	Password      *string `json:"password"`
}

// validate normalises the form and checks every rule (BR-04: role fixed,
// 18 or older, terms accepted).
func (f *SignUp) validate() error {
	fields := map[string]string{}
	if f.Role != "owner" && f.Role != "broker" && f.Role != "tenant" {
		fields["role"] = "Choose Owner, Broker or Tenant."
	}
	if e, ok := text.Email(f.Email); ok {
		f.Email = e
	} else {
		fields["email"] = "Enter a valid email."
	}
	if n, ok := text.FullName(f.FullName); ok {
		f.FullName = n
	} else {
		fields["fullName"] = "Enter your full name (2 to 80 characters)."
	}
	if !f.AgeConfirmed {
		fields["ageConfirmed"] = "You must be 18 or older."
	}
	if !f.TermsAccepted {
		fields["termsAccepted"] = "Please accept the terms."
	}
	if len(fields) > 0 {
		return apperr.Fields(fields)
	}
	return nil
}

func (s *Service) blocked(ctx context.Context, q db.Querier, kind, value string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM identity.blocked_identities WHERE kind = $1 AND value_hash = $2`,
		kind, s.d.Cipher.Index(kind, value)).Scan(&n)
	return n > 0, err
}

func (s *Service) emailTaken(ctx context.Context, q db.Querier, email string) (bool, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM identity.users WHERE email = $1 AND status <> 'deleted'`, email).Scan(&n)
	return n > 0, err
}

// RequestCode sends an email code for sign-up, sign-in, password reset or
// (signed in) confirming a sensitive change. For sign-in and reset the answer
// is the same whether or not the email has an account (no enumeration).
func (s *Service) RequestCode(ctx context.Context, purpose string, form SignUp, email string, p *auth.Principal) error {
	switch purpose {
	case PurposeSignUp:
		if err := form.validate(); err != nil {
			return err
		}
		email = form.Email
	case PurposeSignIn, PurposeReset:
		e, ok := text.Email(email)
		if !ok {
			return apperr.Field("email", "Enter a valid email.")
		}
		email = e
	case PurposeConfirm:
		if p == nil {
			return apperr.New(apperr.Unauthorized)
		}
		u, err := s.Load(ctx, s.d.Pool, p.UserID)
		if err != nil {
			return err
		}
		return s.limitedSend(ctx, PurposeConfirm, u.Email, u.FullName)
	default:
		return apperr.Field("purpose", "Unknown purpose.")
	}
	if blocked, err := s.blocked(ctx, s.d.Pool, "email", email); err != nil {
		return err
	} else if blocked {
		if purpose == PurposeSignUp {
			return apperr.New(apperr.EmailInUse)
		}
		return nil
	}
	taken, err := s.emailTaken(ctx, s.d.Pool, email)
	if err != nil {
		return err
	}
	switch {
	case purpose == PurposeSignUp && taken:
		return apperr.New(apperr.EmailInUse)
	case purpose != PurposeSignUp && !taken:
		// Spend the same rate-limit budget, send nothing, say nothing.
		return s.d.LimitKey(ctx, "otp:email:"+email, s.d.S().Int(settings.RateEmailOTPHour), time.Hour)
	}
	name := form.FullName
	if purpose != PurposeSignUp {
		_ = s.d.Pool.QueryRow(ctx, `SELECT full_name FROM identity.users WHERE email = $1 AND status <> 'deleted'`, email).Scan(&name)
	}
	return s.limitedSend(ctx, purpose, email, name)
}

// limitedSend applies the email-code limits (section 29.1: 5 per hour per
// email, 20 per hour per IP) and sends.
func (s *Service) limitedSend(ctx context.Context, purpose, email, name string) error {
	if err := s.d.LimitKey(ctx, "otp:email:"+email, s.d.S().Int(settings.RateEmailOTPHour), time.Hour); err != nil {
		return err
	}
	if err := s.d.LimitPeriod(ctx, "otp:email", 4, time.Hour); err != nil { // 4 x 5 = 20 per IP
		return err
	}
	return s.sendEmailCode(ctx, purpose, email, name)
}

// CompleteSignUp verifies the sign-up code and creates the account, with a
// password when one was chosen.
func (s *Service) CompleteSignUp(ctx context.Context, form SignUp, code string) (*User, Tokens, error) {
	if err := form.validate(); err != nil {
		return nil, Tokens{}, err
	}
	if form.Password != nil {
		if err := checkPassword(*form.Password, form.Email); err != nil {
			return nil, Tokens{}, err
		}
	}
	// The code first: hashing a password takes 64 MiB and real time, and is
	// done only for a caller who has shown they hold the email address.
	if err := s.checkCode(ctx, PurposeSignUp, s.emailTarget(form.Email), code, emailCodeAttempts); err != nil {
		return nil, Tokens{}, err
	}
	var hash string
	if form.Password != nil {
		h, err := secure.HashPassword(*form.Password)
		if err != nil {
			return nil, Tokens{}, err
		}
		hash = h
	}
	return s.createAccount(ctx, form, hash, "")
}

func (s *Service) createAccount(ctx context.Context, form SignUp, passwordHash, googleSub string) (*User, Tokens, error) {
	var user *User
	var tokens Tokens
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		if blocked, err := s.blocked(ctx, tx, "email", form.Email); err != nil {
			return err
		} else if blocked {
			return apperr.New(apperr.EmailInUse)
		}
		now := s.d.Now()
		id := ids.New()
		var promo *time.Time
		if form.PromoConsent {
			promo = &now
		}
		var terms int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM content.legal_documents WHERE type = 'terms'`).Scan(&terms); err != nil {
			return err
		}
		var pw, sub *string
		if passwordHash != "" {
			pw = &passwordHash
		}
		if googleSub != "" {
			sub = &googleSub
		}
		_, err := tx.Exec(ctx, `INSERT INTO identity.users (id, role, email, email_verified_at, full_name, password_hash,
				google_sub, promo_consent_at, accepted_terms_version, accepted_terms_at, age_confirmed_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $4, $4, $4, $4)`,
			id, form.Role, form.Email, now, form.FullName, pw, sub, promo, terms)
		if db.UniqueViolation(err, "") {
			return apperr.New(apperr.EmailInUse)
		}
		if err != nil {
			return err
		}
		if terms > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO content.legal_acceptances (user_id, version, accepted_at) VALUES ($1, $2, $3)`,
				id, terms, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO profile.notification_prefs (user_id, enabled, promotional, updated_at)
			VALUES ($1, $2, $3, $4)`, id, notify.Types, form.PromoConsent, now); err != nil {
			return err
		}
		tokens, err = s.startSession(ctx, tx, id, form.Role)
		if err != nil {
			return err
		}
		user, err = s.Load(ctx, tx, id)
		return err
	})
	return user, tokens, err
}

// SignInWithCode signs in with an email code.
func (s *Service) SignInWithCode(ctx context.Context, email, code string) (*User, Tokens, error) {
	email, ok := text.Email(email)
	if !ok {
		return nil, Tokens{}, apperr.Field("email", "Enter a valid email.")
	}
	if err := s.checkCode(ctx, PurposeSignIn, s.emailTarget(email), code, emailCodeAttempts); err != nil {
		return nil, Tokens{}, err
	}
	return s.signIn(ctx, email)
}

func (s *Service) signIn(ctx context.Context, email string) (*User, Tokens, error) {
	return s.signInWhere(ctx, "email = $1", email)
}

// signInID signs in an account found another way (an SMS code to its number).
func (s *Service) signInID(ctx context.Context, id string) (*User, Tokens, error) {
	return s.signInWhere(ctx, "id = $1", id)
}

// signInWhere starts a session for the account matching cond (a fixed
// condition with one argument, never user text).
func (s *Service) signInWhere(ctx context.Context, cond string, arg any) (*User, Tokens, error) {
	var user *User
	var tokens Tokens
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var id, role, status string
		err := tx.QueryRow(ctx, `SELECT id, role, status FROM identity.users WHERE `+cond+` AND status <> 'deleted'`, arg).
			Scan(&id, &role, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.InvalidCode)
		}
		if err != nil {
			return err
		}
		if status == "banned" {
			return apperr.New(apperr.AccountSuspended)
		}
		tokens, err = s.startSession(ctx, tx, id, role)
		if err != nil {
			return err
		}
		user, err = s.Load(ctx, tx, id)
		return err
	})
	return user, tokens, err
}

// SignInWithPassword checks a password. 10 failures in 15 minutes lock the
// account for 15 minutes (section 29.1). Wrong email and wrong password give
// the same answer in the same time.
func (s *Service) SignInWithPassword(ctx context.Context, email, password string) (*User, Tokens, error) {
	email, ok := text.Email(email)
	if !ok || password == "" || len(password) > 256 {
		return nil, Tokens{}, apperr.Msg(apperr.Unauthorized, "The email or password is wrong.")
	}
	if wait, err := s.d.KV.Locked(ctx, "signin:"+email); err != nil {
		return nil, Tokens{}, err
	} else if wait > 0 {
		return nil, Tokens{}, apperr.Retry(apperr.RateLimited, wait)
	}
	if err := s.d.LimitPeriod(ctx, "signin", 30, time.Minute); err != nil {
		return nil, Tokens{}, err
	}
	var hash *string
	err := s.d.Pool.QueryRow(ctx, `SELECT password_hash FROM identity.users WHERE email = $1 AND status <> 'deleted'`, email).Scan(&hash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, Tokens{}, err
	}
	stored := ""
	if hash != nil {
		stored = *hash
	}
	if !secure.CheckPassword(stored, password) {
		n, err := s.d.KV.Failures(ctx, "signin:"+email, 15*time.Minute)
		if err != nil {
			return nil, Tokens{}, err
		}
		if n >= s.d.S().Int(settings.RateSignInFails) {
			_ = s.d.KV.Lock(ctx, "signin:"+email, 15*time.Minute)
			_ = s.d.KV.ClearFailures(ctx, "signin:"+email)
		}
		return nil, Tokens{}, apperr.Msg(apperr.Unauthorized, "The email or password is wrong.")
	}
	_ = s.d.KV.ClearFailures(ctx, "signin:"+email)
	return s.signIn(ctx, email)
}

// ResetPassword sets a new password with a reset code and signs out every
// other session (AUTH-02).
func (s *Service) ResetPassword(ctx context.Context, email, code, password string) error {
	email, ok := text.Email(email)
	if !ok {
		return apperr.Field("email", "Enter a valid email.")
	}
	if err := checkPassword(password, email); err != nil {
		return err
	}
	if err := s.checkCode(ctx, PurposeReset, s.emailTarget(email), code, emailCodeAttempts); err != nil {
		return err
	}
	hash, err := secure.HashPassword(password)
	if err != nil {
		return err
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `UPDATE identity.users SET password_hash = $2, updated_at = $3
			WHERE email = $1 AND status <> 'deleted' RETURNING id`, email, hash, s.d.Now()).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.InvalidCode)
		}
		if err != nil {
			return err
		}
		_ = s.d.KV.ClearFailures(ctx, "signin:"+email)
		return s.RevokeAll(ctx, tx, id, "", "passwordReset")
	})
}

// Google signs in with a verified Google ID token. It links to an existing
// account with the same verified email; a new Google user must still choose a
// role (no account yet answers NOT_FOUND, AUTH-03).
func (s *Service) Google(ctx context.Context, idToken string, form *SignUp) (*User, Tokens, error) {
	if err := s.d.Feature(settings.FeatureGoogleSignIn); err != nil {
		return nil, Tokens{}, err
	}
	if s.d.Google == nil {
		return nil, Tokens{}, apperr.New(apperr.Unavailable)
	}
	if err := s.d.LimitPeriod(ctx, "google", 20, time.Minute); err != nil {
		return nil, Tokens{}, err
	}
	id, err := s.d.Google.Verify(ctx, idToken)
	if err != nil {
		return nil, Tokens{}, apperr.Msg(apperr.Unauthorized, "Google sign-in could not be verified.")
	}
	email, ok := text.Email(id.Email)
	if !ok {
		return nil, Tokens{}, apperr.Msg(apperr.Unauthorized, "Google sign-in could not be verified.")
	}
	var userID string
	err = s.d.Pool.QueryRow(ctx, `SELECT id FROM identity.users WHERE (google_sub = $1 OR email = $2) AND status <> 'deleted'
		ORDER BY (google_sub = $1) DESC LIMIT 1`, id.Subject, email).Scan(&userID)
	switch {
	case err == nil:
		if _, err := s.d.Pool.Exec(ctx, `UPDATE identity.users SET google_sub = $2, updated_at = $3 WHERE id = $1 AND google_sub IS NULL`,
			userID, id.Subject, s.d.Now()); err != nil {
			return nil, Tokens{}, err
		}
		// The account found (by Google ID first), never a second lookup by
		// email: after an email change (AUTH-08) the Google email may be
		// nobody's, or another account's.
		return s.signInID(ctx, userID)
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, Tokens{}, err
	case form == nil:
		return nil, Tokens{}, apperr.New(apperr.NotFound)
	}
	form.Email = email
	if strings.TrimSpace(form.FullName) == "" {
		form.FullName = id.Name
	}
	form.Password = nil
	if err := form.validate(); err != nil {
		return nil, Tokens{}, err
	}
	return s.createAccount(ctx, *form, "", id.Subject)
}

// ---------------------------------------------------------------- passwords

// checkPassword applies AUTH-02: 8 to 64 characters, not a listed common or
// breached password, and not the email itself.
func checkPassword(password, email string) error {
	if !text.PasswordLength(password) {
		return apperr.Msg(apperr.WeakPassword, "Use 8 to 64 characters.")
	}
	lower := strings.ToLower(password)
	local, _, _ := strings.Cut(email, "@")
	if lower == email || (len(local) >= 4 && strings.Contains(lower, local)) {
		return apperr.Msg(apperr.WeakPassword, "Do not use your email in your password.")
	}
	if commonPassword(lower) {
		return apperr.Msg(apperr.WeakPassword, "This password is too common. Please choose another.")
	}
	return nil
}

// SessionRevoked reads from the database whether a session was revoked or has
// ended; used instead of the Redis deny-list during a Redis outage.
func (s *Service) SessionRevoked(ctx context.Context, sessionID string) (bool, error) {
	if !ids.Valid(sessionID) {
		return true, nil
	}
	var active bool
	err := s.d.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM identity.sessions WHERE id = $1::uuid AND revoked_at IS NULL
		AND expires_at > $2)`, sessionID, s.d.Now()).Scan(&active)
	return !active, err
}
