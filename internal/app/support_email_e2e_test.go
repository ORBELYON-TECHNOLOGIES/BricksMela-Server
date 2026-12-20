package app_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// postEmail is the Cloudflare Email Worker forwarding a raw message.
func postEmail(t *testing.T, e *apptest.Env, raw string, secret string) (int, map[string]any) {
	t.Helper()
	body := []byte(strings.ReplaceAll(raw, "\n", "\r\n"))
	ts := strconv.FormatInt(e.Clock.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	req, _ := http.NewRequest(http.MethodPost, e.Server.URL+"/v1/webhooks/support-email", bytes.NewReader(body))
	req.Header.Set("Content-Type", "message/rfc822")
	req.Header.Set("X-BM-Timestamp", ts)
	req.Header.Set("X-BM-Signature", hex.EncodeToString(mac.Sum(nil)))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// TestSupportEmailBecomesTicket covers SUP-02: an email to support@ becomes a
// ticket; staff answer it by email.
func TestSupportEmailBecomesTicket(t *testing.T) {
	e := apptest.New(t)
	raw := `From: "Asha Kumar" <asha.kumar@example.com>
To: support@bricksmela.com
Subject: I was charged twice
Message-ID: <m1@example.com>
Content-Type: text/plain; charset=utf-8

Please check order 123.
`
	if status, _ := postEmail(t, e, raw, "wrong-secret"); status != http.StatusUnauthorized {
		t.Fatalf("a forged post: %d", status)
	}
	status, res := postEmail(t, e, raw, "test-email-secret")
	if status != http.StatusOK || res["ticketId"] == nil {
		t.Fatalf("email: %d %v", status, res)
	}
	// Cloudflare retries a delivery: still one ticket.
	if _, again := postEmail(t, e, raw, "test-email-secret"); again["ticketId"] != res["ticketId"] {
		t.Fatalf("redelivery made a second ticket: %v", again)
	}
	// An out-of-office reply makes no ticket.
	if status, _ := postEmail(t, e, "From: asha.kumar@example.com\nAuto-Submitted: auto-replied\nSubject: Away\n\nback Monday\n",
		"test-email-secret"); status != http.StatusNoContent {
		t.Fatalf("auto reply: %d", status)
	}

	agent := staff(t, e, "help@bricksmela.com", "Help Desk", false, map[string][]string{"tickets": {"view", "edit"}})
	list := agent.c.Do(http.MethodGet, "/tickets", nil, "").Must(t, http.StatusOK).Body["items"].([]any)
	if len(list) != 1 {
		t.Fatalf("tickets: %v", list)
	}
	item := list[0].(map[string]any)
	ticket := item["ticket"].(map[string]any)
	msgs := ticket["messages"].([]any)
	if item["source"] != "email" || item["userName"] != "asha.kumar@example.com" ||
		!strings.Contains(msgs[0].(map[string]any)["text"].(string), "Subject: I was charged twice") {
		t.Fatalf("ticket: %v", item)
	}

	// The staff reply goes back by email.
	agent.c.Do(http.MethodPost, "/tickets/"+ticket["id"].(string)+"/messages", map[string]any{"message": "We have refunded the second payment.",
		"resolve": true}, "").Must(t, http.StatusNoContent)
	e.RunJobs("email")
	found := false
	for _, m := range e.Mail.Sent {
		if m.To == "asha.kumar@example.com" && strings.Contains(m.Text, "refunded the second payment") &&
			strings.Contains(m.Subject, "[ticket ") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no reply email: %+v", e.Mail.Sent)
	}
}
