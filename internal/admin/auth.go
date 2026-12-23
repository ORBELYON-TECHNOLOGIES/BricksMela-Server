// Package admin is the staff API under /admin/v1 (section 17, ADMIN): a
// separate token audience, password plus mandatory TOTP sign-in, 8-hour
// sessions (1 phone + the web panel), per-feature permissions checked on the
// server, TOTP re-confirmation for sensitive writes, and an insert-only audit
// log of every action.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/core"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/secure"
	"bricksmela/backend/internal/platform/text"
)

// Features and actions (bm admin AdminFeature / AdminAction).
var (
	Features = []string{"dashboard", "moderation", "users", "tickets", "refunds", "prices", "promoCodes", "settings", "staff", "audit", "content"}
	Actions  = []string{"view", "create", "edit", "approve", "delete"}
)

// Staff is a staff account as the admin app sees it.
type Staff struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	Email        string              `json:"email"`
	IsSuperAdmin bool                `json:"isSuperAdmin"`
	Disabled     bool                `json:"disabled"`
	Permissions  map[string][]string `json:"permissions"`
	// MustChangePassword: signed in with a temporary password; every other
	// action waits until it is changed.
	MustChangePassword bool `json:"mustChangePassword"`
}

// Can reports a permission; Super Admins can do everything.
func (s *Staff) Can(feature, action string) bool {
	return s.IsSuperAdmin || slices.Contains(s.Permissions[feature], action)
}

func scanStaff(row pgx.Row) (*Staff, []byte, string, int64, error) {
	st := &Staff{}
	var perms, totp []byte
	var hash string
	var lastStep int64
	err := row.Scan(&st.ID, &st.Name, &st.Email, &st.IsSuperAdmin, &st.Disabled, &st.MustChangePassword, &perms, &hash, &totp, &lastStep)
	if err != nil {
		return nil, nil, "", 0, err
	}
	st.Permissions = map[string][]string{}
	_ = json.Unmarshal(perms, &st.Permissions)
	return st, totp, hash, lastStep, nil
}

const staffSelect = `SELECT id::text, name, email, is_super_admin, disabled, must_change_password, permissions, password_hash,
	totp_enc, totp_last_step FROM admin.staff`

type Service struct {
	d *core.Deps
}

// staffFor loads the signed-in staff member, refusing disabled accounts.
func (s *Service) staffFor(ctx context.Context) (*Staff, error) {
	p, err := auth.Require(ctx)
	if err != nil {
		return nil, err
	}
	st, _, _, _, err := scanStaff(s.d.Pool.QueryRow(ctx, staffSelect+` WHERE id = $1`, p.UserID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperr.New(apperr.Unauthorized)
	}
	if err != nil {
		return nil, err
	}
	if st.Disabled {
		return nil, apperr.New(apperr.Unauthorized)
	}
	return st, nil
}

// require returns the staff member if they hold feature/action.
func (s *Service) require(ctx context.Context, feature, action string) (*Staff, error) {
	return s.requireAny(ctx, feature, action)
}

// requireAny returns the staff member if they hold at least one of the
// actions of feature.
func (s *Service) requireAny(ctx context.Context, feature string, actions ...string) (*Staff, error) {
	st, err := s.staffFor(ctx)
	if err != nil {
		return nil, err
	}
	if st.MustChangePassword {
		return nil, apperr.Msg(apperr.Forbidden, "Please change your temporary password first.")
	}
	if !slices.ContainsFunc(actions, func(action string) bool { return st.Can(feature, action) }) {
		return nil, apperr.New(apperr.Forbidden)
	}
	return st, nil
}

// ChangePassword replaces the staff member's password after checking the
// current one and a fresh TOTP code; other sessions are signed out.
func (s *Service) ChangePassword(ctx context.Context, current, next, totp string) error {
	st, err := s.staffFor(ctx)
	if err != nil {
		return err
	}
	p, _ := auth.From(ctx)
	if text.Len(next) < 12 || text.Len(next) > 128 {
		return apperr.Field("newPassword", "Use 12 to 128 characters.")
	}
	if next == current || strings.Contains(strings.ToLower(next), strings.Split(st.Email, "@")[0]) {
		return apperr.Field("newPassword", "Choose a new password that does not contain your email.")
	}
	hash, err := secure.HashPassword(next)
	if err != nil {
		return err
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var stored string
		if err := tx.QueryRow(ctx, `SELECT password_hash FROM admin.staff WHERE id = $1 FOR UPDATE`, st.ID).Scan(&stored); err != nil {
			return err
		}
		if !secure.CheckPassword(stored, current) {
			return apperr.Field("currentPassword", "The current password is wrong.")
		}
		if err := s.confirmTOTP(ctx, tx, st.ID, totp); err != nil {
			return err
		}
		now := s.d.Now()
		if _, err := tx.Exec(ctx, `UPDATE admin.staff SET password_hash = $2, must_change_password = false, updated_at = $3 WHERE id = $1`,
			st.ID, hash, now); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id::text FROM admin.staff_sessions WHERE staff_id = $1 AND revoked_at IS NULL AND id::text <> $2`,
			st.ID, p.SessionID)
		if err != nil {
			return err
		}
		others, err := db.Strings(rows)
		if err != nil {
			return err
		}
		for _, id := range others {
			if err := s.revoke(ctx, tx, id); err != nil {
				return err
			}
		}
		return Audit(ctx, tx, now, st.ID, "staff.passwordChanged", "staff:"+st.ID, "", nil, nil)
	})
}

// confirmTOTP checks a fresh TOTP code for a sensitive write (ADMIN-02,
// SEC-07); a code is accepted once.
func (s *Service) confirmTOTP(ctx context.Context, tx pgx.Tx, staffID, code string) error {
	if !text.OTP(code) {
		return apperr.Msg(apperr.InvalidCode, "Enter the 6-digit code from your authenticator app.")
	}
	var enc []byte
	var last int64
	if err := tx.QueryRow(ctx, `SELECT totp_enc, totp_last_step FROM admin.staff WHERE id = $1 FOR UPDATE`, staffID).Scan(&enc, &last); err != nil {
		return err
	}
	secret, err := s.d.Cipher.Open(enc, "totp:"+staffID)
	if err != nil {
		return err
	}
	step, ok := secure.CheckTOTP(secret, code, s.d.Now())
	if !ok || step <= last {
		return apperr.Msg(apperr.InvalidCode, "The code is wrong or was already used.")
	}
	_, err = tx.Exec(ctx, `UPDATE admin.staff SET totp_last_step = $2 WHERE id = $1`, staffID, step)
	return err
}

// Audit writes one audit entry: who, what, before / after, when and why.
func Audit(ctx context.Context, tx pgx.Tx, now time.Time, staffID, action, target, reason string, before, after any) error {
	b, _ := json.Marshal(before)
	a, _ := json.Marshal(after)
	if before == nil {
		b = nil
	}
	if after == nil {
		a = nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO admin.audit_log (id, staff_id, action, target, reason, before, after, at)
		VALUES ($1, nullif($2, '')::uuid, $3, $4, $5, $6, $7, $8)`, ids.New(), staffID, action, target, reason, b, a, now)
	return err
}

// ---------------------------------------------------------------- sign-in

// SignIn checks email and password and returns a short TOTP challenge.
func (s *Service) SignIn(ctx context.Context, email, password string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" || password == "" || len(password) > 256 {
		return "", apperr.Msg(apperr.Unauthorized, "The email or password is wrong.")
	}
	if wait, err := s.d.KV.Locked(ctx, "staff:"+email); err != nil {
		return "", err
	} else if wait > 0 {
		return "", apperr.Retry(apperr.RateLimited, wait)
	}
	if err := s.d.LimitPeriod(ctx, "staff:signin", 10, time.Minute); err != nil {
		return "", err
	}
	st, _, hash, _, err := scanStaff(s.d.Pool.QueryRow(ctx, staffSelect+` WHERE lower(email) = $1`, email))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if !secure.CheckPassword(hash, password) || st == nil || st.Disabled {
		if n, err := s.d.KV.Failures(ctx, "staff:"+email, 15*time.Minute); err == nil && n >= 5 {
			_ = s.d.KV.Lock(ctx, "staff:"+email, 15*time.Minute)
			_ = s.d.KV.ClearFailures(ctx, "staff:"+email)
		}
		return "", apperr.Msg(apperr.Unauthorized, "The email or password is wrong.")
	}
	_ = s.d.KV.ClearFailures(ctx, "staff:"+email)
	challenge := secure.Token(32)
	_, err = s.d.Pool.Exec(ctx, `INSERT INTO admin.challenges (token_hash, staff_id, kind, expires_at) VALUES ($1, $2, $3, $4)`,
		secure.TokenHash(challenge), st.ID, clientKind(ctx), s.d.Now().Add(5*time.Minute))
	return challenge, err
}

func clientKind(ctx context.Context) string {
	if httpx.ClientOf(ctx).Browser {
		return "web"
	}
	return "phone"
}

// StaffTokens are a staff sign-in result.
type StaffTokens struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	Staff        *Staff `json:"staff,omitempty"`
}

// VerifyTOTP completes sign-in. One phone session and one web session at a
// time; signing in again on the same kind replaces the older session.
func (s *Service) VerifyTOTP(ctx context.Context, challenge, code string) (*StaffTokens, error) {
	if challenge == "" || len(challenge) > 128 {
		return nil, apperr.New(apperr.Unauthorized)
	}
	var out *StaffTokens
	wrong := false
	var staffID string
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var kind string
		var attempts int
		var expires time.Time
		err := tx.QueryRow(ctx, `SELECT staff_id::text, kind, attempts, expires_at FROM admin.challenges WHERE token_hash = $1 FOR UPDATE`,
			secure.TokenHash(challenge)).Scan(&staffID, &kind, &attempts, &expires)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.Unauthorized)
		}
		if err != nil {
			return err
		}
		if attempts >= 5 || !expires.After(s.d.Now()) {
			_, _ = tx.Exec(ctx, `DELETE FROM admin.challenges WHERE token_hash = $1`, secure.TokenHash(challenge))
			return apperr.New(apperr.Unauthorized)
		}
		// Wrong codes are counted per account, across challenges: each new
		// challenge would otherwise give five more guesses to someone who
		// has the password.
		if wait, err := s.d.KV.Locked(ctx, totpLockKey+staffID); err != nil {
			return err
		} else if wait > 0 {
			return apperr.Retry(apperr.RateLimited, wait)
		}
		if err := s.confirmTOTP(ctx, tx, staffID, code); err != nil {
			if !apperr.Is(err, apperr.InvalidCode) {
				return err
			}
			wrong = true
			_, e := tx.Exec(ctx, `UPDATE admin.challenges SET attempts = attempts + 1 WHERE token_hash = $1`, secure.TokenHash(challenge))
			if e != nil {
				return e
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `DELETE FROM admin.challenges WHERE token_hash = $1`, secure.TokenHash(challenge)); err != nil {
			return err
		}
		now := s.d.Now()
		rows, err := tx.Query(ctx, `SELECT id::text FROM admin.staff_sessions WHERE staff_id = $1 AND kind = $2 AND revoked_at IS NULL`, staffID, kind)
		if err != nil {
			return err
		}
		old, err := db.Strings(rows)
		if err != nil {
			return err
		}
		for _, id := range old {
			if err := s.revoke(ctx, tx, id); err != nil {
				return err
			}
		}
		sid := ids.New()
		refresh := secure.Token(32)
		if _, err := tx.Exec(ctx, `INSERT INTO admin.staff_sessions (id, staff_id, kind, refresh_hash, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6)`, sid, staffID, kind, secure.TokenHash(refresh), now, now.Add(s.d.Cfg.StaffSessionTTL)); err != nil {
			return err
		}
		st, _, _, _, err := scanStaff(tx.QueryRow(ctx, staffSelect+` WHERE id = $1`, staffID))
		if err != nil {
			return err
		}
		if err := Audit(ctx, tx, now, staffID, "staff.signIn", "staff:"+staffID, "", nil, map[string]string{"kind": kind}); err != nil {
			return err
		}
		out = &StaffTokens{AccessToken: s.access(staffID, sid), RefreshToken: refresh, Staff: st}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if wrong {
		if n, err := s.d.KV.Failures(ctx, totpLockKey+staffID, totpLockWindow); err == nil && n >= totpLockAfter {
			_ = s.d.KV.Lock(ctx, totpLockKey+staffID, totpLockWindow)
			_ = s.d.KV.ClearFailures(ctx, totpLockKey+staffID)
			slog.WarnContext(ctx, "staff sign-in locked: too many wrong authenticator codes", "staff", staffID)
		}
		return nil, apperr.New(apperr.InvalidCode)
	}
	_ = s.d.KV.ClearFailures(ctx, totpLockKey+staffID)
	return out, nil
}

// A staff account's sign-in is locked for 15 minutes after 10 wrong
// authenticator codes within 15 minutes. With the three codes valid at any
// moment that leaves a guesser, even with the password, about 1 chance in
// 8,000 a day.
const (
	totpLockKey    = "staff:totp:"
	totpLockAfter  = 10
	totpLockWindow = 15 * time.Minute
)

func (s *Service) access(staffID, sid string) string {
	return s.d.Tokens.Issue(auth.Principal{UserID: staffID, SessionID: sid, Role: "staff", Audience: auth.AudienceStaff},
		min(s.d.Cfg.AccessTokenTTL, s.d.Cfg.StaffSessionTTL))
}

func (s *Service) revoke(ctx context.Context, tx pgx.Tx, sid string) error {
	if _, err := tx.Exec(ctx, `UPDATE admin.staff_sessions SET revoked_at = $2 WHERE id = $1 AND revoked_at IS NULL`, sid, s.d.Now()); err != nil {
		return err
	}
	return s.d.KV.Deny(ctx, sid, s.d.Cfg.AccessTokenTTL+time.Minute)
}

// Refresh rotates a staff refresh token within the 8-hour session.
func (s *Service) Refresh(ctx context.Context, refresh string) (*StaffTokens, error) {
	if refresh == "" || len(refresh) > 128 {
		return nil, apperr.New(apperr.Unauthorized)
	}
	var out *StaffTokens
	reused := false
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		h := secure.TokenHash(refresh)
		var sid, staffID string
		var revoked *time.Time
		var expires time.Time
		var current bool
		err := tx.QueryRow(ctx, `SELECT s.id::text, s.staff_id::text, s.revoked_at, s.expires_at, s.refresh_hash = $1
			FROM admin.staff_sessions s JOIN admin.staff st ON st.id = s.staff_id AND NOT st.disabled
			WHERE s.refresh_hash = $1 OR s.previous_hash = $1 FOR UPDATE OF s`, h).Scan(&sid, &staffID, &revoked, &expires, &current)
		if errors.Is(err, pgx.ErrNoRows) {
			return apperr.New(apperr.Unauthorized)
		}
		if err != nil {
			return err
		}
		if revoked != nil || !expires.After(s.d.Now()) {
			return apperr.New(apperr.Unauthorized)
		}
		if !current {
			reused = true
			return s.revoke(ctx, tx, sid)
		}
		next := secure.Token(32)
		if _, err := tx.Exec(ctx, `UPDATE admin.staff_sessions SET previous_hash = refresh_hash, refresh_hash = $2 WHERE id = $1`,
			sid, secure.TokenHash(next)); err != nil {
			return err
		}
		out = &StaffTokens{AccessToken: s.access(staffID, sid), RefreshToken: next}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if reused {
		return nil, apperr.New(apperr.Unauthorized)
	}
	return out, nil
}

// CheckPrincipal refuses tokens of disabled staff or ended sessions.
func (s *Service) CheckPrincipal(ctx context.Context, p auth.Principal) error {
	var ok bool
	err := s.d.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM admin.staff_sessions s JOIN admin.staff st ON st.id = s.staff_id
		WHERE s.id = $1 AND s.staff_id = $2 AND s.revoked_at IS NULL AND s.expires_at > $3 AND NOT st.disabled)`,
		p.SessionID, p.UserID, s.d.Now()).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return apperr.New(apperr.Unauthorized)
	}
	return nil
}

// ---------------------------------------------------------------- account set-up

// CreateStaff creates a staff account and returns its temporary password and
// TOTP secret (shown once, to be entered in an authenticator app).
func CreateStaff(ctx context.Context, d *core.Deps, tx pgx.Tx, email, name string, super bool, perms map[string][]string) (password, totpSecret, id string, err error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if _, ok := text.Email(email); !ok {
		return "", "", "", apperr.Field("email", "Enter a valid email.")
	}
	n, ok := text.FullName(name)
	if !ok {
		return "", "", "", apperr.Field("name", "Enter the full name.")
	}
	password = secure.Token(15)
	hash, err := secure.HashPassword(password)
	if err != nil {
		return "", "", "", err
	}
	totpSecret = secure.NewTOTPSecret()
	id = ids.New()
	permsJSON, _ := json.Marshal(cleanPermissions(perms))
	now := d.Now()
	_, err = tx.Exec(ctx, `INSERT INTO admin.staff (id, email, name, password_hash, totp_enc, is_super_admin, permissions,
			must_change_password, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8, $8)`, id, email, n, hash, d.Cipher.Seal(totpSecret, "totp:"+id), super, permsJSON, now)
	if db.UniqueViolation(err, "") {
		return "", "", "", apperr.Msg(apperr.Conflict, "A staff account with this email exists.")
	}
	if err != nil && strings.Contains(err.Error(), "at most two Super Admins") {
		return "", "", "", apperr.Msg(apperr.Conflict, "There are already two Super Admins.")
	}
	return password, totpSecret, id, err
}

// cleanPermissions keeps only known features and actions.
func cleanPermissions(in map[string][]string) map[string][]string {
	out := map[string][]string{}
	for f, acts := range in {
		if !slices.Contains(Features, f) {
			continue
		}
		var keep []string
		for _, a := range acts {
			if slices.Contains(Actions, a) && !slices.Contains(keep, a) {
				keep = append(keep, a)
			}
		}
		if len(keep) > 0 {
			out[f] = keep
		}
	}
	return out
}
