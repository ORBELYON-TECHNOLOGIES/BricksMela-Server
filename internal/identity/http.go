package identity

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/httpx"
)

const appCheckHeader = "X-Firebase-AppCheck"

// Mount registers the identity endpoints on the /v1 router (section 25.2).
func (s *Service) Mount(r chi.Router) {
	r.Post("/auth/email/otp", httpx.H(s.handleRequestCode))
	r.Post("/auth/email/verify", httpx.H(s.handleVerify))
	r.Post("/auth/password/signup", httpx.H(s.handlePasswordSignUp))
	r.Post("/auth/password/login", httpx.H(s.handlePasswordLogin))
	r.Post("/auth/password/reset", httpx.H(s.handlePasswordReset))
	r.Post("/auth/google", httpx.H(s.handleGoogle))
	r.Post("/auth/phone/otp", httpx.H(s.handlePhoneCode))
	r.Post("/auth/phone/verify", httpx.H(s.handlePhoneVerify))
	r.Post("/auth/refresh", httpx.H(s.handleRefresh))
	r.Post("/auth/logout", httpx.H(s.handleLogout))

	r.Get("/me", httpx.H(s.handleMe))
	r.Patch("/me", httpx.H(s.handleChangeName))
	r.Delete("/me", httpx.H(s.handleDelete))
	r.Post("/me/verify/whatsapp", httpx.H(s.handleWhatsApp))
	r.Post("/me/verify/whatsapp/confirm", httpx.H(s.handleWhatsAppConfirm))
	r.Post("/me/calling-number", httpx.H(s.handleCallingNumber))
	r.Post("/me/calling-number/confirm", httpx.H(s.handleCallingNumberConfirm))
	r.Delete("/me/calling-number", httpx.H(s.handleRemoveCallingNumber))
	r.Get("/me/kyc", httpx.H(s.handleKYCStatus))
	r.Post("/me/kyc", httpx.H(s.handleKYCStart))
	r.Post("/me/kyc/check", httpx.H(s.handleKYCCheck))
	r.Get("/kyc/return", httpx.H(s.handleKYCReturn))
	r.Post("/me/email/change", httpx.H(s.handleEmailChange))
	r.Post("/me/email/change/confirm", httpx.H(s.handleEmailChangeConfirm))
	r.Post("/me/legal/accept", httpx.H(s.handleAcceptLegal))
	r.Get("/me/notifications", httpx.H(s.handlePrefs))
	r.Patch("/me/notifications", httpx.H(s.handleSavePrefs))
	r.Post("/me/devices", httpx.H(s.handleDevice))

	r.Post("/account-deletion/request", httpx.H(s.handleWebDeletion))
	r.Post("/account-deletion/confirm", httpx.H(s.handleWebDeletionConfirm))
}

type session struct {
	User *User `json:"user"`
	Tokens
}

func (s *Service) handleRequestCode(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Purpose string `json:"purpose"`
		SignUp
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	// A retried request (same Idempotency-Key) never sends a second code; the
	// same key for a different request is refused, not silently dropped.
	key, keyErr := httpx.IdempotencyKey(r)
	if keyErr == nil {
		// Only what says whose code it is: the form's password stays out.
		hash, err := httpx.RequestHash([]string{in.Purpose, in.Email})
		if err != nil {
			return err
		}
		fresh, err := s.d.KV.SetNX(r.Context(), "idem:otp:"+key, hash, 10*time.Minute)
		if err != nil {
			return err
		}
		if !fresh {
			first, _, err := s.d.KV.Get(r.Context(), "idem:otp:"+key)
			if err != nil {
				return err
			}
			if err := httpx.SameRequest(first, hash); err != nil {
				return err
			}
			return httpx.NoContent(w)
		}
	}
	var p *auth.Principal
	if pr, ok := auth.From(r.Context()); ok {
		p = &pr
	}
	if err := s.RequestCode(r.Context(), in.Purpose, in.SignUp, in.Email, p); err != nil {
		if keyErr == nil {
			// No code went out, so the key must not answer the app's next
			// try with "already sent".
			_ = s.d.KV.Del(context.WithoutCancel(r.Context()), "idem:otp:"+key)
		}
		return err
	}
	return httpx.NoContent(w)
}

// handleVerify signs in with a code, or completes a passwordless sign-up when
// the sign-up fields are sent with it.
func (s *Service) handleVerify(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Code string `json:"code"`
		SignUp
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "otp:verify", 20); err != nil {
		return err
	}
	var u *User
	var t Tokens
	var err error
	if in.Role != "" {
		in.Password = nil
		u, t, err = s.CompleteSignUp(r.Context(), in.SignUp, in.Code)
	} else {
		u, t, err = s.SignInWithCode(r.Context(), in.Email, in.Code)
	}
	if err != nil {
		return err
	}
	return httpx.OK(w, session{User: u, Tokens: t})
}

func (s *Service) handlePasswordSignUp(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Code string `json:"code"`
		SignUp
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if in.Password == nil {
		return apperr.Field("password", "Choose a password.")
	}
	if err := s.d.Limit(r.Context(), "otp:verify", 20); err != nil {
		return err
	}
	u, t, err := s.CompleteSignUp(r.Context(), in.SignUp, in.Code)
	if err != nil {
		return err
	}
	return httpx.OK(w, session{User: u, Tokens: t})
}

func (s *Service) handlePasswordLogin(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	u, t, err := s.SignInWithPassword(r.Context(), in.Email, in.Password)
	if err != nil {
		return err
	}
	return httpx.OK(w, session{User: u, Tokens: t})
}

func (s *Service) handlePasswordReset(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email    string `json:"email"`
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "otp:verify", 20); err != nil {
		return err
	}
	if err := s.ResetPassword(r.Context(), in.Email, in.Code, in.Password); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleGoogle(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		IDToken string  `json:"idToken"`
		SignUp  *SignUp `json:"signUp"`
	}
	if err := httpx.Decode(r, &in, 16<<10); err != nil {
		return err
	}
	u, t, err := s.Google(r.Context(), in.IDToken, in.SignUp)
	if err != nil {
		return err
	}
	return httpx.OK(w, session{User: u, Tokens: t})
}

func (s *Service) handleRefresh(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		RefreshToken string `json:"refreshToken"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "refresh", 30); err != nil {
		return err
	}
	t, err := s.Refresh(r.Context(), in.RefreshToken)
	if err != nil {
		return err
	}
	return httpx.OK(w, t)
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		AllDevices bool `json:"allDevices"`
	}
	if err := httpx.DecodeOptional(r, &in, 0); err != nil {
		return err
	}
	if err := s.SignOut(r.Context(), p, in.AllDevices); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleMe(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	u, err := s.Load(r.Context(), s.d.Pool, p.UserID)
	if err != nil {
		return err
	}
	return httpx.OK(w, u)
}

func (s *Service) handleChangeName(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		FullName string `json:"fullName"`
		Code     string `json:"code"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	u, err := s.ChangeName(r.Context(), p, in.FullName, in.Code)
	if err != nil {
		return err
	}
	return httpx.OK(w, u)
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Code string `json:"code"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.DeleteAccount(r.Context(), p, in.Code); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleWhatsApp(w http.ResponseWriter, r *http.Request) error {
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
	if err := s.RequestWhatsAppCode(r.Context(), p, in.Number); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleWhatsAppConfirm(w http.ResponseWriter, r *http.Request) error {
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
	u, err := s.ConfirmWhatsAppCode(r.Context(), p, in.Number, in.Code)
	if err != nil {
		return err
	}
	return httpx.OK(w, u)
}

func (s *Service) handleEmailChange(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Email string `json:"email"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	if err := s.RequestEmailChange(r.Context(), p, in.Email); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleEmailChangeConfirm(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Email   string `json:"email"`
		OldCode string `json:"oldCode"`
		NewCode string `json:"newCode"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "otp:verify", 20); err != nil {
		return err
	}
	u, err := s.ConfirmEmailChange(r.Context(), p, in.Email, in.OldCode, in.NewCode)
	if err != nil {
		return err
	}
	return httpx.OK(w, u)
}

func (s *Service) handleAcceptLegal(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		Version int `json:"version"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	u, err := s.AcceptLegal(r.Context(), p, in.Version)
	if err != nil {
		return err
	}
	return httpx.OK(w, u)
}

func (s *Service) handlePrefs(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	prefs, err := s.Prefs(r.Context(), p.UserID)
	if err != nil {
		return err
	}
	return httpx.OK(w, prefs)
}

func (s *Service) handleSavePrefs(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in Prefs
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	prefs, err := s.SavePrefs(r.Context(), p.UserID, in)
	if err != nil {
		return err
	}
	return httpx.OK(w, prefs)
}

func (s *Service) handleDevice(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	var in struct {
		PushToken string `json:"pushToken"`
		Platform  string `json:"platform"`
	}
	if err := httpx.Decode(r, &in, 8<<10); err != nil {
		return err
	}
	if err := s.RegisterDevice(r.Context(), p, in.PushToken, in.Platform); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleWebDeletion(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email          string `json:"email"`
		TurnstileToken string `json:"turnstileToken"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.RequestWebDeletion(r.Context(), in.Email, in.TurnstileToken); err != nil {
		return err
	}
	return httpx.NoContent(w)
}

func (s *Service) handleWebDeletionConfirm(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	if err := httpx.Decode(r, &in, 0); err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "otp:verify", 20); err != nil {
		return err
	}
	if err := s.ConfirmWebDeletion(r.Context(), in.Email, in.Code); err != nil {
		return err
	}
	return httpx.NoContent(w)
}
