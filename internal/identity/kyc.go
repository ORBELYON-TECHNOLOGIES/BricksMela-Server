package identity

import (
	"context"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"bricksmela/backend/internal/notify"
	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/auth"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/platform/text"
	"bricksmela/backend/internal/providers/kyc"
)

// e-KYC through DigiLocker with Setu (MOD-05, code ready): a publisher
// consents in DigiLocker; the server reads the e-Aadhaar, keeps only the
// minimal result and revokes access at once. A match with the account name
// earns the 'Verified ID' badge and, in the e-KYC go-live mode, auto-live.

// KYC is the user's verification state.
type KYC struct {
	Status     string     `json:"status"` // none, pending, verified, nameMismatch, failed
	VerifiedAt *time.Time `json:"verifiedAt"`
	Last4      *string    `json:"aadhaarLast4"`
	URL        string     `json:"url,omitempty"` // where to consent (a start only)
}

func (s *Service) kycOn() error {
	// DigiLocker returns the user to the public API address, so it is needed.
	if !s.d.S().Bool(settings.FeatureEKYC) || s.d.KYC == nil || s.d.Cfg.PublicBaseURL == "" {
		return apperr.New(apperr.Unavailable)
	}
	return nil
}

// StartKYC begins a DigiLocker request for a publisher.
func (s *Service) StartKYC(ctx context.Context, p auth.Principal) (*KYC, error) {
	if err := s.kycOn(); err != nil {
		return nil, err
	}
	if p.Role != "owner" && p.Role != "broker" {
		return nil, apperr.New(apperr.Forbidden)
	}
	if err := s.RequireActive(ctx, p.UserID); err != nil {
		return nil, err
	}
	if k, err := s.KYCStatus(ctx, p.UserID); err != nil {
		return nil, err
	} else if k.Status == "verified" {
		return nil, apperr.Msg(apperr.Conflict, "Your ID is already verified.")
	}
	if err := s.d.LimitKey(ctx, "kyc:start:"+p.UserID, 5, 24*time.Hour); err != nil {
		return nil, err
	}
	req, err := s.d.KYC.Start(ctx, s.d.Cfg.PublicBaseURL+"/v1/kyc/return")
	if errors.Is(err, kyc.ErrNotConfigured) {
		return nil, apperr.New(apperr.Unavailable)
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.d.Pool.Exec(ctx, `INSERT INTO identity.kyc (user_id, status, request_id, started_at, valid_until)
		VALUES ($1, 'pending', $2, $3, $4)
		ON CONFLICT (user_id) DO UPDATE SET status = 'pending', request_id = excluded.request_id, started_at = excluded.started_at,
			valid_until = excluded.valid_until, verified_at = NULL, aadhaar_last4 = NULL, failure = NULL`,
		p.UserID, req.ID, s.d.Now(), req.ValidUntil); err != nil {
		return nil, err
	}
	return &KYC{Status: "pending", URL: req.URL}, nil
}

// KYCStatus is the user's state ("none" before any attempt).
func (s *Service) KYCStatus(ctx context.Context, userID string) (*KYC, error) {
	k := &KYC{}
	err := s.d.Pool.QueryRow(ctx, `SELECT status, verified_at, aadhaar_last4 FROM identity.kyc WHERE user_id = $1`, userID).
		Scan(&k.Status, &k.VerifiedAt, &k.Last4)
	if errors.Is(err, pgx.ErrNoRows) {
		return &KYC{Status: "none"}, nil
	}
	return k, err
}

// CheckKYC finishes the user's pending request (the app calls it when the
// user comes back, in case the browser redirect did not reach the server).
func (s *Service) CheckKYC(ctx context.Context, p auth.Principal) (*KYC, error) {
	if err := s.kycOn(); err != nil {
		return nil, err
	}
	var requestID string
	err := s.d.Pool.QueryRow(ctx, `SELECT request_id FROM identity.kyc WHERE user_id = $1 AND status = 'pending'`, p.UserID).Scan(&requestID)
	if err == nil {
		if err := s.completeKYC(ctx, requestID); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return s.KYCStatus(ctx, p.UserID)
}

// completeKYC reads the result from the provider (never from the browser's
// redirect), stores the minimal result and revokes access.
func (s *Service) completeKYC(ctx context.Context, requestID string) error {
	var userID, fullName string
	var validUntil time.Time
	err := s.d.Pool.QueryRow(ctx, `SELECT k.user_id::text, u.full_name, k.valid_until FROM identity.kyc k
		JOIN identity.users u ON u.id = k.user_id WHERE k.request_id = $1 AND k.status = 'pending'`, requestID).
		Scan(&userID, &fullName, &validUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // unknown, or already decided
	}
	if err != nil {
		return err
	}
	who, err := s.d.KYC.Fetch(ctx, requestID)
	switch {
	case errors.Is(err, kyc.ErrNotAuthenticated):
		if s.d.Now().After(validUntil) {
			return s.failKYC(ctx, userID, requestID, "expired")
		}
		return nil // the user has not finished yet
	case errors.Is(err, kyc.ErrNotFound):
		return s.failKYC(ctx, userID, requestID, "expired")
	case errors.Is(err, kyc.ErrAadhaarNotLinked):
		return s.failKYC(ctx, userID, requestID, "aadhaarNotLinked")
	case err != nil:
		return err
	}
	// Access to the user's DigiLocker ends as soon as the result is read.
	if err := s.d.KYC.Revoke(context.WithoutCancel(ctx), requestID); err != nil {
		slog.WarnContext(ctx, "kyc revoke failed", "err", err)
	}
	return db.Tx(ctx, s.d.Pool, func(tx pgx.Tx) error {
		// The name is read again with the account locked: a name change
		// made while the ID was being read is compared, not missed.
		if err := tx.QueryRow(ctx, `SELECT full_name FROM identity.users WHERE id = $1 FOR UPDATE`, userID).Scan(&fullName); err != nil {
			return err
		}
		status := "verified"
		if !text.NameMatches(who.Name, fullName) {
			status = "nameMismatch"
		}
		tag, err := tx.Exec(ctx, `UPDATE identity.kyc SET status = $3, verified_at = CASE WHEN $3 = 'verified' THEN $4::timestamptz END,
				aadhaar_last4 = $5 WHERE user_id = $1 AND request_id = $2 AND status = 'pending'`,
			userID, requestID, status, s.d.Now(), who.Last4)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		title, body := "Your ID is verified", "The Verified ID badge now shows on your listings."
		if status == "nameMismatch" {
			title, body = "ID name does not match", "The name on your Aadhaar is different from your account name. Update your name and try again."
		}
		return notify.PushTx(ctx, s.d, tx, notify.PushArgs{UserID: userID, Title: title, Body: body,
			Data: map[string]string{"screen": "kyc"}})
	})
}

func (s *Service) failKYC(ctx context.Context, userID, requestID, reason string) error {
	_, err := s.d.Pool.Exec(ctx, `UPDATE identity.kyc SET status = 'failed', failure = $3
		WHERE user_id = $1 AND request_id = $2 AND status = 'pending'`, userID, requestID, reason)
	return err
}

// HTTP

func (s *Service) handleKYCStart(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	if err := s.d.RequireIntegrity(r.Context(), r.Header.Get(appCheckHeader)); err != nil {
		return err
	}
	k, err := s.StartKYC(r.Context(), p)
	if err != nil {
		return err
	}
	return httpx.OK(w, k)
}

func (s *Service) handleKYCStatus(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	k, err := s.KYCStatus(r.Context(), p.UserID)
	if err != nil {
		return err
	}
	return httpx.OK(w, k)
}

func (s *Service) handleKYCCheck(w http.ResponseWriter, r *http.Request) error {
	p, err := auth.Require(r.Context())
	if err != nil {
		return err
	}
	if err := s.d.Limit(r.Context(), "kyc:check", 20); err != nil {
		return err
	}
	k, err := s.CheckKYC(r.Context(), p)
	if err != nil {
		return err
	}
	return httpx.OK(w, k)
}

// handleKYCReturn is where DigiLocker sends the browser back. Its query is
// untrusted: the result is always read from Setu by the server. The page
// shows no personal data.
func (s *Service) handleKYCReturn(w http.ResponseWriter, r *http.Request) error {
	if err := s.d.Limit(r.Context(), "kyc:return", 30); err != nil {
		return err
	}
	q := r.URL.Query()
	id := q.Get("id")
	msg := "We could not verify your ID. Please return to the BricksMela app and try again."
	if id != "" && len(id) <= 64 && s.kycOn() == nil {
		var userID string
		err := s.d.Pool.QueryRow(r.Context(), `SELECT user_id::text FROM identity.kyc WHERE request_id = $1`, id).Scan(&userID)
		switch {
		case err == nil && q.Get("success") != "True" && q.Get("success") != "true":
			_ = s.failKYC(r.Context(), userID, id, "declined")
		case err == nil:
			if err := s.completeKYC(r.Context(), id); err != nil {
				slog.WarnContext(r.Context(), "kyc completion failed", "err", err)
			}
		}
		if err == nil {
			if k, err := s.KYCStatus(r.Context(), userID); err == nil && k.Status == "verified" {
				msg = "Your ID is verified. You can return to the BricksMela app."
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	_, err := w.Write([]byte(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<title>BricksMela</title></head><body style="font-family:Arial,sans-serif;max-width:480px;margin:15vh auto;padding:0 16px;color:#1b1f3b;text-align:center">` +
		`<h1 style="font-size:22px">BricksMela</h1><p style="font-size:17px;line-height:1.5">` + html.EscapeString(msg) + `</p></body></html>`))
	return err
}
