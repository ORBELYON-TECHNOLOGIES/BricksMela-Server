package support

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

func crlf(s string) []byte { return []byte(strings.ReplaceAll(s, "\n", "\r\n")) }

func TestParseEmail(t *testing.T) {
	plain := crlf(`From: "Asha Kumar" <Asha.Kumar@Example.com>
To: support@bricksmela.com
Subject: =?UTF-8?B?UmVmdW5kIOKCuTEwMA==?=
Message-ID: <abc123@mail.example.com>
Content-Type: text/plain; charset=utf-8
Content-Transfer-Encoding: quoted-printable

I paid twice for the tenant plan. Please refund =E2=82=B9100.
`)
	e, err := ParseEmail(plain)
	if err != nil {
		t.Fatal(err)
	}
	if e.From != "asha.kumar@example.com" || e.Subject != "Refund ₹100" || e.MessageID != "abc123@mail.example.com" ||
		!strings.Contains(e.Text, "refund ₹100") {
		t.Fatalf("plain: %+v", e)
	}

	multi := crlf(`From: owner@example.com
Subject: Listing help
Content-Type: multipart/mixed; boundary="b1"

--b1
Content-Type: multipart/alternative; boundary="b2"

--b2
Content-Type: text/plain; charset=utf-8
Content-Transfer-Encoding: base64

TXkgbGlzdGluZyBpcyBzdHVjayBpbiByZXZpZXcu
--b2
Content-Type: text/html; charset=utf-8

<p>My listing is stuck in review.</p>
--b2--
--b1
Content-Type: application/pdf
Content-Disposition: attachment; filename="x.pdf"

JVBERi0xLjQ=
--b1--
`)
	e, err = ParseEmail(multi)
	if err != nil {
		t.Fatal(err)
	}
	if e.Text != "My listing is stuck in review." {
		t.Fatalf("multipart: %q", e.Text)
	}

	htmlOnly := crlf(`From: tenant@example.com
Subject: Hi
Content-Type: text/html

<html><style>p{color:red}</style><body><p>Cannot sign in &amp; reset</p><script>x()</script></body></html>
`)
	e, err = ParseEmail(htmlOnly)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(e.Text, "<") || strings.Contains(e.Text, "color") || strings.Contains(e.Text, "x()") ||
		!strings.Contains(e.Text, "Cannot sign in & reset") {
		t.Fatalf("html only: %q", e.Text)
	}

	for name, raw := range map[string]string{
		"auto reply": "From: a@example.com\nAuto-Submitted: auto-replied\nSubject: Out of office\n\nAway",
		"bounce":     "From: MAILER-DAEMON@example.com\nSubject: Undelivered\n\nfailed",
		"list":       "From: a@example.com\nList-Id: <news.example.com>\nSubject: News\n\nnews",
		"no-reply":   "From: no-reply@example.com\nSubject: Receipt\n\nthanks",
	} {
		if _, err := ParseEmail(crlf(raw)); !errors.Is(err, ErrIgnoredEmail) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ParseEmail(crlf("From: not an address\nSubject: x\n\nhello")); err == nil {
		t.Error("an invalid sender was accepted")
	}
}

func sign(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts, 10) + "."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyInbound(t *testing.T) {
	now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	body := []byte("raw email")
	ts := now.Unix()
	good := sign("s3cret", ts, body)
	if !VerifyInbound("s3cret", strconv.FormatInt(ts, 10), good, body, now) {
		t.Fatal("a good signature was refused")
	}
	for name, ok := range map[string]bool{
		"wrong secret":  VerifyInbound("other", strconv.FormatInt(ts, 10), good, body, now),
		"changed body":  VerifyInbound("s3cret", strconv.FormatInt(ts, 10), good, []byte("raw emai1"), now),
		"replayed late": VerifyInbound("s3cret", strconv.FormatInt(ts, 10), good, body, now.Add(6*time.Minute)),
		"no secret":     VerifyInbound("", strconv.FormatInt(ts, 10), good, body, now),
		"bad timestamp": VerifyInbound("s3cret", "soon", good, body, now),
	} {
		if ok {
			t.Errorf("%s: accepted", name)
		}
	}
}
