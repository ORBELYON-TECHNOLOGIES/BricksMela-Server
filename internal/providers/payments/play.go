package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/oauth2"
)

// Google Play

// Play is the Google Play Developer API for the app's in-app purchases.
type Play struct {
	PackageName string
	Tokens      oauth2.TokenSource
	Client      *http.Client
	BaseURL     string // default https://androidpublisher.googleapis.com/androidpublisher/v3
}

func (p *Play) base() string {
	if p.BaseURL != "" {
		return p.BaseURL
	}
	return "https://androidpublisher.googleapis.com/androidpublisher/v3"
}

func (p *Play) call(ctx context.Context, method, path string, body any, out any) error {
	if p.Tokens == nil || p.PackageName == "" {
		return ErrNotConfigured
	}
	tok, err := p.Tokens.Token()
	if err != nil {
		return fmt.Errorf("play: auth: %w", err)
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method,
		p.base()+"/applications/"+url.PathEscape(p.PackageName)+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		// The address of a purchase call holds the purchase token, and a
		// transport error quotes the address: only its cause is kept.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("play: %s: %w", method, err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &ProviderError{Status: res.StatusCode}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// PlayPurchase is a verified Google Play purchase.
type PlayPurchase struct {
	OrderID             string
	Purchased           bool // paid and not cancelled or refunded
	Acknowledged        bool
	ExpiryTime          time.Time // subscriptions only
	AutoRenewing        bool
	ObfuscatedAccountID string
	// ProductID is the subscription product the token was bought for
	// (subscriptions only; a one-time token is verified against its product).
	ProductID string
}

// VerifyProduct verifies a one-time product purchase token.
func (p *Play) VerifyProduct(ctx context.Context, productID, token string) (PlayPurchase, error) {
	var out struct {
		OrderID              string `json:"orderId"`
		PurchaseState        int    `json:"purchaseState"` // 0 purchased, 1 cancelled, 2 pending
		AcknowledgementState int    `json:"acknowledgementState"`
		ObfuscatedAccountID  string `json:"obfuscatedExternalAccountId"`
	}
	err := p.call(ctx, http.MethodGet, "/purchases/products/"+url.PathEscape(productID)+"/tokens/"+url.PathEscape(token), nil, &out)
	if err != nil {
		// Never "purchased" on a failed check (state 0 is also the zero value).
		return PlayPurchase{}, err
	}
	return PlayPurchase{OrderID: out.OrderID, Purchased: out.PurchaseState == 0,
		Acknowledged: out.AcknowledgementState == 1, ObfuscatedAccountID: out.ObfuscatedAccountID}, nil
}

// AcknowledgeProduct acknowledges a one-time purchase, as Google requires
// within three days.
func (p *Play) AcknowledgeProduct(ctx context.Context, productID, token string) error {
	return p.call(ctx, http.MethodPost, "/purchases/products/"+url.PathEscape(productID)+"/tokens/"+url.PathEscape(token)+":acknowledge",
		map[string]any{}, nil)
}

// VerifySubscription verifies an auto-renewing purchase (subscriptionsv2).
func (p *Play) VerifySubscription(ctx context.Context, token string) (PlayPurchase, error) {
	var out struct {
		LatestOrderID        string `json:"latestOrderId"`
		SubscriptionState    string `json:"subscriptionState"`
		AcknowledgementState string `json:"acknowledgementState"`
		ExternalAccount      struct {
			ObfuscatedExternalAccountID string `json:"obfuscatedExternalAccountId"`
		} `json:"externalAccountIdentifiers"`
		LineItems []struct {
			ProductID        string    `json:"productId"`
			ExpiryTime       time.Time `json:"expiryTime"`
			AutoRenewingPlan *struct {
				AutoRenewEnabled bool `json:"autoRenewEnabled"`
			} `json:"autoRenewingPlan"`
		} `json:"lineItems"`
	}
	if err := p.call(ctx, http.MethodGet, "/purchases/subscriptionsv2/tokens/"+url.PathEscape(token), nil, &out); err != nil {
		return PlayPurchase{}, err
	}
	pp := PlayPurchase{
		OrderID:             out.LatestOrderID,
		Purchased:           out.SubscriptionState == "SUBSCRIPTION_STATE_ACTIVE" || out.SubscriptionState == "SUBSCRIPTION_STATE_IN_GRACE_PERIOD",
		Acknowledged:        out.AcknowledgementState == "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED",
		ObfuscatedAccountID: out.ExternalAccount.ObfuscatedExternalAccountID,
	}
	if len(out.LineItems) > 0 {
		pp.ProductID = out.LineItems[0].ProductID
		pp.ExpiryTime = out.LineItems[0].ExpiryTime
		pp.AutoRenewing = out.LineItems[0].AutoRenewingPlan != nil && out.LineItems[0].AutoRenewingPlan.AutoRenewEnabled
	}
	return pp, nil
}

// CancelSubscription stops the renewals of a subscription at the buyer's
// request. The period already paid for runs to its end.
func (p *Play) CancelSubscription(ctx context.Context, token string) error {
	return p.call(ctx, http.MethodPost, "/purchases/subscriptionsv2/tokens/"+url.PathEscape(token)+":cancel",
		map[string]any{"cancellationContext": map[string]any{"cancellationType": "USER_REQUESTED_STOP_RENEWALS"}}, nil)
}

// AcknowledgeSubscription acknowledges a subscription purchase.
func (p *Play) AcknowledgeSubscription(ctx context.Context, productID, token string) error {
	return p.call(ctx, http.MethodPost, "/purchases/subscriptions/"+url.PathEscape(productID)+"/tokens/"+url.PathEscape(token)+":acknowledge",
		map[string]any{}, nil)
}
