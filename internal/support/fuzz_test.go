package support

import (
	"testing"
	"time"
)

// FuzzParseEmail: any message the email worker forwards is parsed or
// refused, never a failure, and a signature check on any input is a clean
// yes or no (SUP-02).
func FuzzParseEmail(f *testing.F) {
	f.Add([]byte("From: a@b.com\r\nSubject: Hi\r\nContent-Type: text/plain\r\n\r\nHello"))
	f.Add([]byte("From: \"Asha\" <asha@example.com>\r\nContent-Type: multipart/alternative; boundary=x\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\nHi\r\n--x--"))
	f.Add([]byte("Subject: =?UTF-8?B?UmVmdW5kIOKCuTEwMA==?=\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n=E2=82=B9100="))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, raw []byte) {
		e, err := ParseEmail(raw)
		if err == nil && len(e.Text) > len(raw)*4+1024 {
			t.Fatalf("a %d-byte message gave %d bytes of text", len(raw), len(e.Text))
		}
		_ = VerifyInbound("secret", "1700000000", string(raw), raw, time.Unix(1700000000, 0))
	})
}
