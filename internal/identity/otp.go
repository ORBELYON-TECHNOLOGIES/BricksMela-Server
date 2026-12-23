package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/secure"
	"bricksmela/backend/internal/providers/messaging"
)

// One-time code purposes. A code made for one purpose and address never
// works for another (the hash binds both).
const (
	PurposeSignUp      = "signUp"
	PurposeSignIn      = "signIn"
	PurposeReset       = "passwordReset"
	PurposeConfirm     = "confirm"
	PurposeEmailOld    = "emailChangeOld"
	PurposeEmailNew    = "emailChangeNew"
	PurposeWhatsApp    = "whatsapp"
	PurposeWebDeletion = "webDeletion"
)

// Email codes: 6 digits, valid 10 minutes, 5 attempts, resend after 60 s (AUTH-01).
const (
	emailCodeTTL      = 10 * time.Minute
	emailCodeAttempts = 5
	resendAfter       = 60 * time.Second
)

// issueCode stores the hash of a new code and returns the code for sending.
// It refuses a resend inside the resend window.
func (s *Service) issueCode(ctx context.Context, q db.Querier, purpose string, target []byte, ttl, resend time.Duration) (string, error) {
	now := s.d.Now()
	var last *time.Time
	err := q.QueryRow(ctx, `SELECT max(created_at) FROM identity.otps WHERE purpose = $1 AND target_hash = $2`, purpose, target).Scan(&last)
	if err != nil {
		return "", err
	}
	if last != nil && now.Sub(*last) < resend {
		return "", apperr.Retry(apperr.RateLimited, resend-now.Sub(*last))
	}
	code := secure.Code(6)
	// Older codes for the same purpose stop working: only the newest counts.
	if _, err := q.Exec(ctx, `UPDATE identity.otps SET consumed_at = $3 WHERE purpose = $1 AND target_hash = $2 AND consumed_at IS NULL`,
		purpose, target, now); err != nil {
		return "", err
	}
	_, err = q.Exec(ctx, `INSERT INTO identity.otps (id, purpose, target_hash, code_hash, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		ids.New(), purpose, target, s.d.Cipher.CodeHash(purpose, fmt.Sprintf("%x", target), code), now, now.Add(ttl))
	return code, err
}

// checkCode consumes a valid code or returns INVALID_CODE. It runs in its
// own transaction so a wrong guess is always counted, even when the caller's
// work later fails; at the attempt limit the code stops working.
func (s *Service) checkCode(ctx context.Context, purpose string, target []byte, code string, attempts int) error {
	if len(code) != 6 {
		return apperr.New(apperr.InvalidCode)
	}
	now := s.d.Now()
	wrong := false
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		var id string
		var hash []byte
		var tries int
		err := tx.QueryRow(ctx, `SELECT id, code_hash, attempts FROM identity.otps
			WHERE purpose = $1 AND target_hash = $2 AND consumed_at IS NULL AND expires_at > $3
			ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, purpose, target, now).Scan(&id, &hash, &tries)
		if errors.Is(err, pgx.ErrNoRows) {
			wrong = true
			return nil
		}
		if err != nil {
			return err
		}
		if tries >= attempts {
			wrong = true
			return nil
		}
		if !secure.Equal(hash, s.d.Cipher.CodeHash(purpose, fmt.Sprintf("%x", target), code)) {
			wrong = true
			_, err := tx.Exec(ctx, `UPDATE identity.otps SET attempts = attempts + 1,
				consumed_at = CASE WHEN attempts + 1 >= $2 THEN $3 ELSE consumed_at END WHERE id = $1`, id, attempts, now)
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE identity.otps SET consumed_at = $2 WHERE id = $1`, id, now)
		return err
	})
	if err != nil {
		return err
	}
	if wrong {
		return apperr.New(apperr.InvalidCode)
	}
	return nil
}

func (s *Service) emailTarget(email string) []byte { return s.d.Cipher.Index("email", email) }

// sendEmailCode issues and emails a code. The code is sent during the
// request and never stored in plain form (not even in a job).
func (s *Service) sendEmailCode(ctx context.Context, purpose, email, name string) error {
	code, err := s.issueCode(ctx, s.d.Pool, purpose, s.emailTarget(email), emailCodeTTL, resendAfter)
	if err != nil {
		return err
	}
	subject, intro := emailCodeCopy(purpose)
	text := fmt.Sprintf("Hello %s,\n\n%s\n\n%s\n\nThe code is valid for 10 minutes. Never share it with anyone, including BricksMela staff.\n\nIf you did not ask for this, you can ignore this email.",
		greetingName(name), intro, code)
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	err = s.d.Mail.Send(sendCtx, messaging.Email{To: email, ToName: name, Subject: subject, Text: text, HTML: htmlEmail(text)})
	if errors.Is(err, messaging.ErrNotConfigured) {
		return apperr.New(apperr.Unavailable)
	}
	if errors.Is(err, messaging.ErrInvalidRecipient) {
		return apperr.Field("email", "We could not send a code to this email.")
	}
	return err
}

// sendAlreadyRegistered answers a sign-up for an email that has an account.
// The request is answered like any other sign-up, and the owner of the
// email is told here what to do.
func (s *Service) sendAlreadyRegistered(ctx context.Context, email string) error {
	var name string
	_ = s.d.Pool.QueryRow(ctx, `SELECT full_name FROM identity.users WHERE email = $1 AND status <> 'deleted'`, email).Scan(&name)
	text := fmt.Sprintf("Hello %s,\n\nSomeone tried to create a BricksMela account with this email. You already have an account: sign in with this email, or choose Forgot password if you do not remember it.\n\nIf this was not you, you can ignore this email. Nobody can sign in without a code sent to this address or your password.",
		greetingName(name))
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	err := s.d.Mail.Send(sendCtx, messaging.Email{To: email, ToName: name, Subject: "You already have a BricksMela account", Text: text, HTML: htmlEmail(text)})
	if errors.Is(err, messaging.ErrNotConfigured) {
		return apperr.New(apperr.Unavailable)
	}
	if errors.Is(err, messaging.ErrInvalidRecipient) {
		return apperr.Field("email", "We could not send a code to this email.")
	}
	return err
}

func emailCodeCopy(purpose string) (string, string) {
	switch purpose {
	case PurposeSignUp:
		return "Your BricksMela sign-up code", "Use this code to finish creating your BricksMela account:"
	case PurposeReset:
		return "Reset your BricksMela password", "Use this code to set a new password:"
	case PurposeConfirm:
		return "Confirm your BricksMela request", "Use this code to confirm the change you asked for:"
	case PurposeEmailOld:
		return "Confirm your email change", "Someone asked to move your BricksMela account to a new email. Use this code to confirm it was you:"
	case PurposeEmailNew:
		return "Confirm your new email", "Use this code to confirm this email for your BricksMela account:"
	case PurposeWebDeletion:
		return "Confirm account deletion", "Use this code to permanently delete your BricksMela account:"
	}
	return "Your BricksMela sign-in code", "Use this code to sign in to BricksMela:"
}

func greetingName(name string) string {
	if name == "" {
		return "there"
	}
	return name
}
