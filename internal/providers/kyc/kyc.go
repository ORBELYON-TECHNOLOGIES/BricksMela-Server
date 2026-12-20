// Package kyc verifies a publisher's identity through DigiLocker (Aadhaar)
// with Setu (MOD-05, code ready), behind the KYCProvider interface of
// section 23. Only a minimal result leaves this package: never the Aadhaar
// number, date of birth, address, photo or XML.
package kyc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrNotConfigured means no Setu credentials in this deployment.
var ErrNotConfigured = errors.New("kyc: provider not configured")

// ErrNotFound means the request ID is unknown or expired at the provider.
var ErrNotFound = errors.New("kyc: request not found")

// ErrNotAuthenticated means the user has not finished (or revoked) consent.
var ErrNotAuthenticated = errors.New("kyc: user not authenticated")

// ErrAadhaarNotLinked means the user's DigiLocker has no Aadhaar.
var ErrAadhaarNotLinked = errors.New("kyc: aadhaar not linked")

// Request is a started verification: send the user to URL before ValidUntil.
type Request struct {
	ID         string
	URL        string
	ValidUntil time.Time
}

// Identity is the minimal result kept: the name to match with the account
// and the last four digits of the masked Aadhaar number.
type Identity struct {
	Name  string
	Last4 string
}

// Provider is the KYCProvider interface (section 23).
type Provider interface {
	Start(ctx context.Context, redirectURL string) (Request, error)
	// Fetch returns the verified identity once the user has consented.
	Fetch(ctx context.Context, requestID string) (Identity, error)
	// Revoke ends the provider's access to the user's DigiLocker.
	Revoke(ctx context.Context, requestID string) error
}

// Setu is the Setu DigiLocker API (https://docs.setu.co/data/digilocker).
type Setu struct {
	BaseURL           string // https://dg-sandbox.setu.co or https://dg.setu.co
	ClientID          string
	ClientSecret      string
	ProductInstanceID string
	Client            *http.Client
}

var defaultClient = &http.Client{Timeout: 15 * time.Second}

func (s *Setu) configured() bool {
	return s.BaseURL != "" && s.ClientID != "" && s.ClientSecret != "" && s.ProductInstanceID != ""
}

func (s *Setu) do(ctx context.Context, method, path string, body any, out any) error {
	if !s.configured() {
		return ErrNotConfigured
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.BaseURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("x-client-id", s.ClientID)
	req.Header.Set("x-client-secret", s.ClientSecret)
	req.Header.Set("x-product-instance-id", s.ProductInstanceID)
	client := s.Client
	if client == nil {
		client = defaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("setu: %w", err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 2<<20))
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("setu: bad response: %w", err)
		}
		return nil
	}
	// The body may hold personal data: only the error code is read.
	var e struct {
		Code  string `json:"code"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	code := e.Code + e.Error.Code
	switch {
	case res.StatusCode == http.StatusNotFound:
		return ErrNotFound
	case res.StatusCode == http.StatusUnauthorized:
		return ErrNotAuthenticated
	case res.StatusCode == http.StatusBadRequest && strings.Contains(code, "aadhaar_not_linked"):
		return ErrAadhaarNotLinked
	default:
		return fmt.Errorf("setu: status %d %s", res.StatusCode, code)
	}
}

// Start creates a DigiLocker request; the user consents at URL and is sent
// back to redirectURL.
func (s *Setu) Start(ctx context.Context, redirectURL string) (Request, error) {
	var out struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		ValidUpto string `json:"validUpto"`
	}
	if err := s.do(ctx, http.MethodPost, "/api/digilocker/", map[string]string{"redirectUrl": redirectURL}, &out); err != nil {
		return Request{}, err
	}
	if out.ID == "" || out.URL == "" {
		return Request{}, errors.New("setu: incomplete request")
	}
	if u, err := url.Parse(out.URL); err != nil || u.Scheme != "https" {
		return Request{}, errors.New("setu: consent URL is not https")
	}
	valid, err := time.Parse(time.RFC3339, out.ValidUpto)
	if err != nil {
		valid = time.Now().Add(10 * time.Minute)
	}
	return Request{ID: out.ID, URL: out.URL, ValidUntil: valid}, nil
}

// Fetch checks the request status and reads the e-Aadhaar, keeping only the
// name and the last four digits.
func (s *Setu) Fetch(ctx context.Context, requestID string) (Identity, error) {
	id := url.PathEscape(requestID)
	var st struct {
		Status string `json:"status"`
	}
	if err := s.do(ctx, http.MethodGet, "/api/digilocker/"+id+"/status", nil, &st); err != nil {
		return Identity{}, err
	}
	if st.Status != "authenticated" {
		return Identity{}, ErrNotAuthenticated
	}
	var out struct {
		Aadhaar struct {
			Name         string `json:"name"`
			MaskedNumber string `json:"maskedNumber"`
		} `json:"aadhaar"`
	}
	if err := s.do(ctx, http.MethodGet, "/api/digilocker/"+id+"/aadhaar", nil, &out); err != nil {
		return Identity{}, err
	}
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, out.Aadhaar.MaskedNumber)
	if strings.TrimSpace(out.Aadhaar.Name) == "" || len(digits) < 4 {
		return Identity{}, errors.New("setu: incomplete aadhaar data")
	}
	return Identity{Name: strings.TrimSpace(out.Aadhaar.Name), Last4: digits[len(digits)-4:]}, nil
}

// Revoke ends access to the user's DigiLocker for this request.
func (s *Setu) Revoke(ctx context.Context, requestID string) error {
	err := s.do(ctx, http.MethodGet, "/api/digilocker/"+url.PathEscape(requestID)+"/revoke", nil, nil)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrNotAuthenticated) {
		return nil // already gone
	}
	return err
}
