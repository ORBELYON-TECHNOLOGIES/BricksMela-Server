package identity

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/providers/messaging"
)

// SMS one-time codes through MSG91 (AUTH-04, code ready): sign-in with a
// number already verified on an account, and a separate calling number
// (section 6.3). Switched off: every call answers "not available".
const (
	PurposePhoneSignIn   = "phoneSignIn"
	PurposeCallingNumber = "callingNumber"
)

func (s *Service) smsOn() error {
	if !s.d.S().Bool(settings.FeatureSMSOtp) || s.d.SMS == nil {
		return apperr.New(apperr.Unavailable)
	}
	return nil
}

// sendSMSCode issues and sends a code. Only codes actually sent count
// towards the number's daily limit (the same limits as WhatsApp codes).
func (s *Service) sendSMSCode(ctx context.Context, purpose, n string) error {
	st := s.d.S()
	if used, err := s.d.KV.DailyCount(ctx, "otp:sms:"+n); err != nil {
		return err
	} else if used >= st.Int(settings.OTPPerDay) {
		return apperr.New(apperr.DailyLimit)
	}
	code, err := s.issueCode(ctx, s.d.Pool, purpose, s.d.Cipher.Index("phone", n),
		time.Duration(st.Int(settings.OTPValidityMinutes))*time.Minute, time.Duration(st.Int(settings.OTPResendSeconds))*time.Second)
	if err != nil {
		return err
	}
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	err = s.d.SMS.SendCode(sendCtx, "91"+n, code)
	switch {
	case errors.Is(err, messaging.ErrNotConfigured):
		return apperr.New(apperr.Unavailable)
	case errors.Is(err, messaging.ErrInvalidRecipient):
		return apperr.Field("number", "This number cannot receive SMS.")
	case err != nil:
		return err
	}
	_, _, err = s.d.KV.Daily(ctx, "otp:sms:"+n, st.Int(settings.OTPPerDay))
	return err
}

// accountByNumber finds the open account whose verified WhatsApp or calling
// number is n ("" when none).
func (s *Service) accountByNumber(ctx context.Context, q db.Querier, n string) (string, error) {
	var id string
	err := q.QueryRow(ctx, `SELECT u.id::text FROM identity.users u
		WHERE u.status NOT IN ('deleted', 'banned') AND (
			EXISTS (SELECT 1 FROM identity.numbers n WHERE n.user_id = u.id AND n.number_hash = $1) OR
			EXISTS (SELECT 1 FROM identity.calling_numbers c WHERE c.user_id = u.id AND c.number_hash = $1))
		ORDER BY u.created_at LIMIT 1`, s.d.Cipher.Index("phone", n)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// RequestPhoneSignIn sends a sign-in code by SMS to a number verified on an
// account. Unknown numbers get the same answer and no code, so the endpoint
// never tells whether a number has an account.
func (s *Service) RequestPhoneSignIn(ctx context.Context, number string) error {
	if err := s.smsOn(); err != nil {
		return err
	}
	n, ok := text.Mobile(number)
	if !ok {
		return apperr.Field("number", "Enter a valid 10-digit Indian mobile number.")
	}
	if err := s.d.LimitKey(ctx, "otp:sms:signin:"+n, 10, time.Hour); err != nil {
		return err
	}
	userID, err := s.accountByNumber(ctx, s.d.Pool, n)
	if err != nil || userID == "" {
		return err
	}
	return s.sendSMSCode(ctx, PurposePhoneSignIn, n)
}

// SignInWithPhone signs in with an SMS code.
func (s *Service) SignInWithPhone(ctx context.Context, number, code string) (*User, Tokens, error) {
	if err := s.smsOn(); err != nil {
		return nil, Tokens{}, err
	}
	n, ok := text.Mobile(number)
	if !ok {
		return nil, Tokens{}, apperr.Field("number", "Enter a valid 10-digit Indian mobile number.")
	}
	if err := s.checkCode(ctx, PurposePhoneSignIn, s.d.Cipher.Index("phone", n), code, s.d.S().Int(settings.OTPAttempts)); err != nil {
		return nil, Tokens{}, err
	}
	userID, err := s.accountByNumber(ctx, s.d.Pool, n)
	if err != nil {
		return nil, Tokens{}, err
	}
	if userID == "" {
		return nil, Tokens{}, apperr.New(apperr.InvalidCode)
	}
	return s.signInID(ctx, userID)
}

// RequestCallingNumberCode sends an SMS code to verify a separate calling
// number.
func (s *Service) RequestCallingNumberCode(ctx context.Context, p auth.Principal, number string) error {
	if err := s.smsOn(); err != nil {
		return err
	}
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
	if u, err := s.Load(ctx, s.d.Pool, p.UserID); err != nil {
		return err
	} else if u.CallingNumber != nil && *u.CallingNumber == n {
		return apperr.Msg(apperr.Conflict, "This number is already verified.")
	}
	if err := s.d.LimitKey(ctx, "otp:sms:acct:"+p.UserID, 10, time.Hour); err != nil {
		return err
	}
	return s.sendSMSCode(ctx, PurposeCallingNumber+":"+p.UserID, n)
}

// ConfirmCallingNumber verifies the code and records the calling number.
func (s *Service) ConfirmCallingNumber(ctx context.Context, p auth.Principal, number, code string) (*User, error) {
	if err := s.smsOn(); err != nil {
		return nil, err
	}
	n, ok := text.Mobile(number)
	if !ok {
		return nil, apperr.Field("number", "Enter a valid 10-digit Indian mobile number.")
	}
	target := s.d.Cipher.Index("phone", n)
	if err := s.checkCode(ctx, PurposeCallingNumber+":"+p.UserID, target, code, s.d.S().Int(settings.OTPAttempts)); err != nil {
		return nil, err
	}
	var user *User
	err := db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO identity.calling_numbers (user_id, number_enc, number_hash, verified_at)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (user_id) DO UPDATE SET number_enc = excluded.number_enc, number_hash = excluded.number_hash,
				verified_at = excluded.verified_at`,
			p.UserID, s.d.Cipher.Seal(n, "call:"+p.UserID), target, s.d.Now())
		if err != nil {
			return err
		}
		user, err = s.Load(ctx, tx, p.UserID)
		return err
	})
	return user, err
}

// RemoveCallingNumber goes back to the WhatsApp number for calls. It works
// with the switch off too, so nobody is left with a number they cannot remove.
func (s *Service) RemoveCallingNumber(ctx context.Context, p auth.Principal) (*User, error) {
	if _, err := s.d.Pool.Exec(ctx, `DELETE FROM identity.calling_numbers WHERE user_id = $1`, p.UserID); err != nil {
		return nil, err
	}
	return s.Load(ctx, s.d.Pool, p.UserID)
}

// CallNumber is the number shared for calls: the verified calling number,
// else the verified WhatsApp number, else "".
func (s *Service) CallNumber(ctx context.Context, q db.Querier, userID string) (string, error) {
	if n, err := s.callingNumber(ctx, q, userID); err != nil || n != "" {
		return n, err
	}
	return s.VerifiedNumber(ctx, q, userID)
}

func (s *Service) callingNumber(ctx context.Context, q db.Querier, userID string) (string, error) {
	var enc []byte
	err := q.QueryRow(ctx, `SELECT number_enc FROM identity.calling_numbers WHERE user_id = $1`, userID).Scan(&enc)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return s.d.Cipher.Open(enc, "call:"+userID)
}

// ---------------------------------------------------------------- HTTP

func (s *Service) handlePhoneCode(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Number string `json:"number"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "otp:sms", 5); err != nil {
		return err
	}
	if err := s.RequestPhoneSignIn(r.Context(), in.Number); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handlePhoneVerify(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Number string `json:"number"`
		Code   string `json:"code"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "otp:verify", 20); err != nil {
		return err
	}
	u, t, err := s.SignInWithPhone(r.Context(), in.Number, in.Code)
	if err != nil {
		return err
	}
	return httpx.OK(w, session{User: u, Tokens: t})
}

func (s *Service) handleCallingNumber(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Number string `json:"number"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	if err := s.RequestCallingNumberCode(r.Context(), p, in.Number); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleCallingNumberConfirm(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Number string `json:"number"`
		Code   string `json:"code"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "otp:verify", 20); err != nil {
		return err
	}
	u, err := s.ConfirmCallingNumber(r.Context(), p, in.Number, in.Code)
	if err != nil {
		return err
	}
	return httpx.OK(w, u)
}

func (s *Service) handleRemoveCallingNumber(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	u, err := s.RemoveCallingNumber(r.Context(), p)
	if err != nil {
		return err
	}
	return httpx.OK(w, u)
}
