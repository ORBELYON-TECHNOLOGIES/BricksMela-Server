package messaging

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func msg91(status int, body string) (*MSG91, *httptest.Server) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	return &MSG91{AuthKey: "k", OTPTemplateID: "t", BaseURL: srv.URL}, srv
}

func TestMSG91Errors(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		status int
		body   string
		want   func(error) bool
	}{
		{"success", 200, `{"type":"success","message":"abc"}`, func(err error) bool { return err == nil }},
		{"bad number", 200, `{"type":"error","message":"Invalid mobile"}`, func(err error) bool { return errors.Is(err, ErrInvalidRecipient) }},
		{"bad request", 400, `{"type":"error"}`, func(err error) bool { return errors.Is(err, ErrInvalidRecipient) }},
		// A refused key is a configuration fault, never a bad number.
		{"refused key", 401, `{"type":"error","message":"Authentication failure"}`, func(err error) bool {
			return err != nil && !errors.Is(err, ErrInvalidRecipient)
		}},
		{"outage", 503, ``, func(err error) bool { return err != nil && !errors.Is(err, ErrInvalidRecipient) }},
		{"200 without success", 200, `{}`, func(err error) bool { return err != nil && !errors.Is(err, ErrInvalidRecipient) }},
	}
	for _, c := range cases {
		m, srv := msg91(c.status, c.body)
		err := m.SendCode(ctx, "919830012345", "123456")
		srv.Close()
		if !c.want(err) {
			t.Errorf("%s: unexpected %v", c.name, err)
		}
	}
	if err := (&MSG91{}).SendCode(ctx, "919830012345", "1"); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("no keys: %v", err)
	}
	if err := (&WhatsApp{}).SendTemplate(ctx, "919830012345", "x", nil); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("WhatsApp without keys: %v", err)
	}
}
