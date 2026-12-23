package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bricksmela/backend/internal/platform/config"
)

// "bm mail test": one email goes to the provider with the stored token and
// sender; a refusal is reported with the provider's codes and never with the
// token.
func TestSendTestEmail(t *testing.T) {
	var authorization string
	var sent map[string]any
	status, answer := http.StatusCreated, `{"data":[{"code":"EM_104"}],"message":"OK"}`
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &sent)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer provider.Close()
	ctx := context.Background()
	m := config.MailSettings{Token: "Zoho-enczapikey s3cret", From: "no-reply@bricksmela.com", FromName: "BricksMela", APIURL: provider.URL}

	var out bytes.Buffer
	if err := SendTestEmail(ctx, m, " Owner@Example.com ", &out); err != nil {
		t.Fatal(err)
	}
	if authorization != "Zoho-enczapikey s3cret" {
		t.Fatalf("authorization %q", authorization)
	}
	from, _ := sent["from"].(map[string]any)
	if from["address"] != "no-reply@bricksmela.com" || sent["subject"] != "BricksMela test email" ||
		!strings.Contains(string(mustJSON(t, sent["to"])), `"address":"owner@example.com"`) {
		t.Fatalf("request: %v", sent)
	}
	if !strings.Contains(out.String(), "from no-reply@bricksmela.com to owner@example.com") || strings.Contains(out.String(), "s3cret") {
		t.Fatalf("output: %s", out.String())
	}

	out.Reset()
	if err := SendTestEmail(ctx, m, "not-an-address", &out); err == nil || !strings.Contains(err.Error(), "is not an email address") {
		t.Fatalf("a bad address: %v", err)
	}
	status, answer = http.StatusUnauthorized, `{"error":{"code":"TM_4001","details":[{"code":"SERR_157","message":"API key is invalid."}]}}`
	err := SendTestEmail(ctx, m, "owner@example.com", &out)
	if err == nil || !strings.Contains(err.Error(), "status 401 (TM_4001, SERR_157)") || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("a wrong token: %v", err)
	}
	status, answer = http.StatusBadRequest, `{"error":{"code":"TM_4001","details":[{"code":"SM_113","target":"to"}]}}`
	if err := SendTestEmail(ctx, m, "owner@example.com", &out); err == nil || !strings.Contains(err.Error(), "refused the address owner@example.com") {
		t.Fatalf("a refused address: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("a failure printed success: %s", out.String())
	}
	m.Token = ""
	if err := SendTestEmail(ctx, m, "owner@example.com", &out); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("no token: %v", err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
