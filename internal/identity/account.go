package identity

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/ist"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/providers/messaging"
)

func httpxDevice(ctx context.Context) string {
	c := httpx.ClientOf(ctx)
	if c.Version != "" {
		return "app " + c.Version
	}
	return "app"
}

// ClosureHook ends what a closed account owns in another module (listings,
// plans, leads) inside the closing transaction. Reason is "deleted" or
// "banned".
type ClosureHook func(ctx context.Context, tx pgx.Tx, userID, reason string) error

// OnClose registers a module's closure work. Called at start-up.
func (s *Service) OnClose(h ClosureHook) { s.closures = append(s.closures, h) }

// RunClosure runs every module's closure work (used by deletion and bans).
func (s *Service) RunClosure(ctx context.Context, tx pgx.Tx, userID, reason string) error {
	for _, h := range s.closures {
		if err := h(ctx, tx, userID, reason); err != nil {
			return err
		}
	}
	return nil
}

// WhatsApp

// RequestWhatsAppCode sends a code to a number over WhatsApp (BR-33): 6
// digits, 10 minutes, 5 attempts, resend after 60 s, at most 5 per number per
// day and 10 per hour per account.
func (s *Service) RequestWhatsAppCode(ctx context.Context, p auth.Principal, number string) error {
	n, ok := text.Mobile(number)
	if !ok {
		return apperr.Field("number", "Enter a valid 10-digit Indian mobile number.")
	}
	if err := s.RequireActive(ctx, p.UserID); err != nil {
		return err
	}
	if blocked, err := s.blocked(ctx, s.d.Pool, "phone", n); err != nil {
		return err
	} else if blocked {
		return apperr.Field("number", "This number cannot be used.")
	}
	// No repeat code for the number already verified on this account.
	if u, err := s.Load(ctx, s.d.Pool, p.UserID); err != nil {
		return err
	} else if u.WhatsAppNumber != nil && *u.WhatsAppNumber == n {
		return apperr.Msg(apperr.Conflict, "This number is already verified.")
	}
	st := s.d.S()
	if err := s.d.LimitKey(ctx, "otp:wa:acct:"+p.UserID, 10, time.Hour); err != nil {
		return err
	}
	// Only codes actually sent count towards the daily limit.
	if used, err := s.d.KV.DailyCount(ctx, "otp:wa:"+n); err != nil {
		return err
	} else if used >= st.Int(settings.OTPPerDay) {
		return apperr.New(apperr.DailyLimit)
	}
	target := s.d.Cipher.Index("phone", n)
	code, err := s.issueCode(ctx, s.d.Pool, PurposeWhatsApp+":"+p.UserID, target,
		time.Duration(st.Int(settings.OTPValidityMinutes))*time.Minute, time.Duration(st.Int(settings.OTPResendSeconds))*time.Second)
	if err != nil {
		return err
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	err = s.d.WhatsApp.SendCode(sendCtx, "91"+n, code)
	switch {
	case errors.Is(err, messaging.ErrNotConfigured):
		return apperr.Msg(apperr.Unavailable, "Number verification on WhatsApp is not available yet. Please try again later.")
	case errors.Is(err, messaging.ErrInvalidRecipient):
		return apperr.Field("number", "This number does not use WhatsApp.")
	case err != nil:
		return err
	}
	// Counted even if the client has gone: the message was sent, and a
	// request dropped at this point must not be a way around the daily cap.
	_, _, err = s.d.KV.Daily(context.WithoutCancel(ctx), "otp:wa:"+n, st.Int(settings.OTPPerDay))
	return err
}

// ConfirmWhatsAppCode verifies the code and records the verified number.
func (s *Service) ConfirmWhatsAppCode(ctx context.Context, p auth.Principal, number, code string) (*User, error) {
	n, ok := text.Mobile(number)
	if !ok {
		return nil, apperr.Field("number", "Enter a valid 10-digit Indian mobile number.")
	}
	target := s.d.Cipher.Index("phone", n)
	if err := s.checkCode(ctx, PurposeWhatsApp+":"+p.UserID, target, code, s.d.S().Int(settings.OTPAttempts)); err != nil {
		return nil, err
	}
	var user *User
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO identity.numbers (user_id, number_enc, number_hash, channel, verified_at)
			VALUES ($1, $2, $3, 'whatsapp', $4)
			ON CONFLICT (user_id) DO UPDATE SET number_enc = excluded.number_enc, number_hash = excluded.number_hash,
				verified_at = excluded.verified_at`,
			p.UserID, s.d.Cipher.Seal(n, "phone:"+p.UserID), target, s.d.Now())
		if err != nil {
			return err
		}
		user, err = s.Load(ctx, tx, p.UserID)
		return err
	})
	return user, err
}

// VerifiedNumber returns the user's verified number, or "" (the server is
// the only source of verification status, BR-33).
func (s *Service) VerifiedNumber(ctx context.Context, q db.Querier, userID string) (string, error) {
	var enc []byte
	err := q.QueryRow(ctx, `SELECT number_enc FROM identity.numbers WHERE user_id = $1`, userID).Scan(&enc)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return s.d.Cipher.Open(enc, "phone:"+userID)
}

// Profile

// ChangeName changes the full name with an email code (AUTH-08). Existing
// declarations keep the old name; the change is recorded.
func (s *Service) ChangeName(ctx context.Context, p auth.Principal, name, code string) (*User, error) {
	n, ok := text.FullName(name)
	if !ok {
		return nil, apperr.Field("fullName", "Enter your full name (2 to 80 characters).")
	}
	u, err := s.Load(ctx, s.d.Pool, p.UserID)
	if err != nil {
		return nil, err
	}
	if err := s.checkCode(ctx, PurposeConfirm, s.emailTarget(u.Email), code, emailCodeAttempts); err != nil {
		return nil, err
	}
	var out *User
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE identity.users SET full_name = $2, updated_at = $3 WHERE id = $1`, p.UserID, n, s.d.Now()); err != nil {
			return err
		}
		if err := audit(ctx, tx, s.d.Now(), "user.nameChanged", p.UserID, u.FullName, n); err != nil {
			return err
		}
		// The ID check vouched for the old name. The name on the ID is not
		// kept, so the new one cannot be compared with it: the Verified ID
		// badge goes until the ID is checked again.
		tag, err := tx.Exec(ctx, `UPDATE identity.kyc SET status = 'failed', failure = 'nameChanged', verified_at = NULL
			WHERE user_id = $1 AND status = 'verified'`, p.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: p.UserID, Title: "Verify your ID again",
				Body: "Your name was changed, so the Verified ID badge was removed. Verify your ID again to get it back.",
				Data: map[string]string{"screen": "kyc"}}); err != nil {
				return err
			}
		}
		out, err = s.Load(ctx, tx, p.UserID)
		return err
	})
	return out, err
}

// RequestEmailChange sends codes to the old and the new email (AUTH-12).
func (s *Service) RequestEmailChange(ctx context.Context, p auth.Principal, newEmail string) error {
	e, ok := text.Email(newEmail)
	if !ok {
		return apperr.Field("email", "Enter a valid email.")
	}
	u, err := s.Load(ctx, s.d.Pool, p.UserID)
	if err != nil {
		return err
	}
	if e == u.Email {
		return apperr.Field("email", "This is already your email.")
	}
	if taken, err := s.emailTaken(ctx, s.d.Pool, e); err != nil {
		return err
	} else if taken {
		return apperr.New(apperr.EmailInUse)
	}
	if blocked, err := s.blocked(ctx, s.d.Pool, "email", e); err != nil {
		return err
	} else if blocked {
		return apperr.New(apperr.EmailInUse)
	}
	if err := s.limitedSend(ctx, PurposeEmailOld, u.Email, u.FullName); err != nil {
		return err
	}
	return s.limitedSend(ctx, PurposeEmailNew, e, u.FullName)
}

// ConfirmEmailChange needs both codes; other devices are signed out.
func (s *Service) ConfirmEmailChange(ctx context.Context, p auth.Principal, newEmail, oldCode, newCode string) (*User, error) {
	e, ok := text.Email(newEmail)
	if !ok {
		return nil, apperr.Field("email", "Enter a valid email.")
	}
	u, err := s.Load(ctx, s.d.Pool, p.UserID)
	if err != nil {
		return nil, err
	}
	if err := s.checkCode(ctx, PurposeEmailOld, s.emailTarget(u.Email), oldCode, emailCodeAttempts); err != nil {
		return nil, err
	}
	if err := s.checkCode(ctx, PurposeEmailNew, s.emailTarget(e), newCode, emailCodeAttempts); err != nil {
		return nil, err
	}
	var out *User
	err = db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE identity.users SET email = $2, email_verified_at = $3, email_unreachable_at = NULL, updated_at = $3
			WHERE id = $1`, p.UserID, e, s.d.Now())
		if db.UniqueViolation(err, "") {
			return apperr.New(apperr.EmailInUse)
		}
		if err != nil {
			return err
		}
		if err := audit(ctx, tx, s.d.Now(), "user.emailChanged", p.UserID, u.Email, e); err != nil {
			return err
		}
		if err := s.RevokeAll(ctx, tx, p.UserID, p.SessionID, "emailChanged"); err != nil {
			return err
		}
		out, err = s.Load(ctx, tx, p.UserID)
		return err
	})
	return out, err
}

// AcceptLegal records acceptance of a material terms change.
func (s *Service) AcceptLegal(ctx context.Context, p auth.Principal, version int) (*User, error) {
	var out *User
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM content.legal_documents WHERE type = 'terms' AND version = $1)`,
			version).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return apperr.Field("version", "Unknown version.")
		}
		now := s.d.Now()
		if _, err := tx.Exec(ctx, `INSERT INTO content.legal_acceptances (user_id, version, accepted_at) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, p.UserID, version, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE identity.users SET accepted_terms_version = greatest(accepted_terms_version, $2),
			accepted_terms_at = $3, updated_at = $3 WHERE id = $1`, p.UserID, version, now); err != nil {
			return err
		}
		var err error
		out, err = s.Load(ctx, tx, p.UserID)
		return err
	})
	return out, err
}

// Prefs are notification preferences (bm_api NotificationPrefs).
type Prefs struct {
	Enabled     []string `json:"enabled"`
	Promotional bool     `json:"promotional"`
}

// Prefs returns the user's notification preferences. A user who never saved
// any has every type on and promotional messages off.
func (s *Service) Prefs(ctx context.Context, userID string) (Prefs, error) {
	p := Prefs{}
	err := s.d.Pool.QueryRow(ctx, `SELECT enabled, promotional FROM profile.notification_prefs WHERE user_id = $1`, userID).
		Scan(&p.Enabled, &p.Promotional)
	if errors.Is(err, pgx.ErrNoRows) {
		return Prefs{Enabled: notify.Types}, nil
	}
	return p, err
}

// SavePrefs stores preferences; the promotional opt-in is recorded as consent.
func (s *Service) SavePrefs(ctx context.Context, userID string, in Prefs) (Prefs, error) {
	var enabled []string
	for _, t := range in.Enabled {
		if slices.Contains(notify.Types, t) && !slices.Contains(enabled, t) {
			enabled = append(enabled, t)
		}
	}
	if enabled == nil {
		enabled = []string{}
	}
	now := s.d.Now()
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO profile.notification_prefs (user_id, enabled, promotional, updated_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (user_id) DO UPDATE SET enabled = excluded.enabled, promotional = excluded.promotional, updated_at = excluded.updated_at`,
			userID, enabled, in.Promotional, now); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE identity.users SET promo_consent_at = CASE WHEN $2 THEN coalesce(promo_consent_at, $3) ELSE NULL END
			WHERE id = $1`, userID, in.Promotional, now)
		return err
	})
	return Prefs{Enabled: enabled, Promotional: in.Promotional}, err
}

// RegisterDevice stores this session's push token. A token names one app
// installation, which is signed in to one session at a time: any other
// session that still holds it is an earlier sign-in on the same phone whose
// sign-out did not reach the server, and loses it. Otherwise that account's
// notifications would go on arriving on a phone someone else now uses.
func (s *Service) RegisterDevice(ctx context.Context, p auth.Principal, token, platform string) error {
	if token == "" || len(token) > 4096 {
		return apperr.Field("pushToken", "Invalid push token.")
	}
	if platform != "ios" && platform != "web" {
		platform = "android"
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM profile.devices WHERE push_token = $1 AND session_id <> $2`, token, p.SessionID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO profile.devices (user_id, session_id, push_token, platform, updated_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (session_id) DO UPDATE SET push_token = excluded.push_token, platform = excluded.platform, updated_at = excluded.updated_at`,
			p.UserID, p.SessionID, token, platform, s.d.Now())
		return err
	})
}

// Deletion

// DeleteAccount deletes the signed-in account after an email code (DATA-02).
func (s *Service) DeleteAccount(ctx context.Context, p auth.Principal, code string) error {
	u, err := s.Load(ctx, s.d.Pool, p.UserID)
	if err != nil {
		return err
	}
	if err := s.checkCode(ctx, PurposeConfirm, s.emailTarget(u.Email), code, emailCodeAttempts); err != nil {
		return err
	}
	return s.closeAccount(ctx, p.UserID)
}

// RequestWebDeletion starts deletion from the public website (Google Play
// requires it). Turnstile protects the form; the answer never reveals whether
// the email has an account.
func (s *Service) RequestWebDeletion(ctx context.Context, email, turnstile string) error {
	e, ok := text.Email(email)
	if !ok {
		return apperr.Field("email", "Enter a valid email.")
	}
	if s.d.Turnstile != nil {
		if err := s.d.Turnstile.Verify(ctx, turnstile, httpx.ClientOf(ctx).IP); err != nil {
			return apperr.Msg(apperr.Forbidden, "Please complete the check and try again.")
		}
	}
	if err := s.d.LimitPeriod(ctx, "webdelete", 4, time.Hour); err != nil {
		return err
	}
	var name string
	err := s.d.Pool.QueryRow(ctx, `SELECT full_name FROM identity.users WHERE email = $1 AND status <> 'deleted'`, e).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.limitedSend(ctx, PurposeWebDeletion, e, name)
}

// ConfirmWebDeletion deletes the account with the emailed code.
func (s *Service) ConfirmWebDeletion(ctx context.Context, email, code string) error {
	e, ok := text.Email(email)
	if !ok {
		return apperr.Field("email", "Enter a valid email.")
	}
	if err := s.checkCode(ctx, PurposeWebDeletion, s.emailTarget(e), code, emailCodeAttempts); err != nil {
		return err
	}
	var id string
	err := s.d.Pool.QueryRow(ctx, `SELECT id FROM identity.users WHERE email = $1 AND status <> 'deleted'`, e).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.New(apperr.InvalidCode)
	}
	if err != nil {
		return err
	}
	return s.closeAccount(ctx, id)
}

// closeAccount deletes an account: sessions revoked, listings deleted, plans
// ended (no refund), leads withdrawn, then the personal data is purged by the
// retention job (PRIV-05 keeps legal records such as invoices and signed
// declarations).
func (s *Service) closeAccount(ctx context.Context, userID string) error {
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		now := s.d.Now()
		var email, name, status string
		var suspendedUntil *time.Time
		err := tx.QueryRow(ctx, `SELECT email, full_name, status, suspended_until FROM identity.users
			WHERE id = $1 AND status <> 'deleted' FOR UPDATE`, userID).Scan(&email, &name, &status, &suspendedUntil)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Deleting the account is no way out of a suspension: the email and
		// the verified numbers cannot be used for another account until the
		// suspension would have ended (for one without an end date: at all).
		if status == "suspended" && (suspendedUntil == nil || suspendedUntil.After(now)) {
			if err := s.block(ctx, tx, userID, email, suspendedUntil); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE identity.users SET status = 'deleted', deleted_at = $2, updated_at = $2 WHERE id = $1`, userID, now); err != nil {
			return err
		}
		if err := s.RevokeAll(ctx, tx, userID, "", "accountDeleted"); err != nil {
			return err
		}
		if err := s.RunClosure(ctx, tx, userID, "deleted"); err != nil {
			return err
		}
		return notify.EmailTx(ctx, s.d, tx, notify.EmailArgs{To: email, Name: name, Subject: "Your BricksMela account was deleted",
			Text: "Hello " + greetingName(name) + ",\n\nYour BricksMela account has been deleted. Personal data is removed or anonymised within 30 days; records the law requires us to keep (such as tax invoices) are kept privately.\n\nThank you for using BricksMela."})
	})
	s.Forget(userID)
	return err
}

func audit(ctx context.Context, tx pgx.Tx, now time.Time, action, target, before, after string) error {
	_, err := tx.Exec(ctx, `INSERT INTO admin.audit_log (id, staff_id, action, target, before, after, at)
		VALUES ($1, NULL, $2, $3, to_jsonb($4::text), to_jsonb($5::text), $6)`, ids.New(), action, target, before, after, now)
	return err
}

// Sanctions (section 3.5)

// Ban removes an account for good: listings removed, plans ended without
// refund, leads withdrawn, sessions revoked; the email and verified number
// can never sign up again.
func (s *Service) Ban(ctx context.Context, tx pgx.Tx, userID, reason string) error {
	var email string
	err := tx.QueryRow(ctx, `UPDATE identity.users SET status = 'banned', suspension_reason = $2, suspended_until = NULL, updated_at = $3
		WHERE id = $1 AND status NOT IN ('deleted', 'banned') RETURNING email`, userID, reason, s.d.Now()).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return apperr.Msg(apperr.Conflict, "This account is already closed.")
	}
	if err != nil {
		return err
	}
	// The email and both verified numbers are blocked from new accounts.
	if err := s.block(ctx, tx, userID, email, nil); err != nil {
		return err
	}
	if err := s.RevokeAll(ctx, tx, userID, "", "banned"); err != nil {
		return err
	}
	if err := s.RunClosure(ctx, tx, userID, "banned"); err != nil {
		return err
	}
	s.Forget(userID)
	return notify.UserEmailTx(ctx, s.d, tx, userID, "Your BricksMela account was closed",
		"Hello,\n\nYour BricksMela account was closed for a breach of our terms: "+reason+"\n\nYou can appeal by replying through our support email.")
}

// Suspend suspends an account until a time (nil: until resolved). The user
// can still sign in and sees the reason; posting, Tag, Show number and
// payments are refused.
func (s *Service) Suspend(ctx context.Context, tx pgx.Tx, userID string, until *time.Time, reason string) error {
	tag, err := tx.Exec(ctx, `UPDATE identity.users SET status = 'suspended', suspended_until = $2, suspension_reason = $3, updated_at = $4
		WHERE id = $1 AND status IN ('active', 'suspended')`, userID, until, reason, s.d.Now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Msg(apperr.Conflict, "This account cannot be suspended.")
	}
	s.Forget(userID)
	body := "Your BricksMela account is suspended: " + reason + "."
	if until != nil {
		body += " The suspension ends on " + until.In(ist.Zone).Format("2 Jan 2006") + "."
	}
	if err := notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: userID, Title: "Account suspended", Body: body}); err != nil {
		return err
	}
	return notify.UserEmailTx(ctx, s.d, tx, userID, "Your BricksMela account is suspended", "Hello,\n\n"+body+"\n\nYou can appeal through Help > Contact support in the app.")
}

// Reinstate returns a suspended account to active.
func (s *Service) Reinstate(ctx context.Context, tx pgx.Tx, userID string) error {
	tag, err := tx.Exec(ctx, `UPDATE identity.users SET status = 'active', suspended_until = NULL, suspension_reason = NULL, updated_at = $2
		WHERE id = $1 AND status = 'suspended'`, userID, s.d.Now())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return apperr.Msg(apperr.Conflict, "This account is not suspended.")
	}
	s.Forget(userID)
	return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: userID, Title: "Account reinstated", Body: "Your BricksMela account is active again."})
}
