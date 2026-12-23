package text

import "testing"

// One mailbox has one spelling. The forms a mail parser also accepts for the
// same mailbox would each be a separate account for one address.
func TestEmailIsTheBareAddress(t *testing.T) {
	accepted := map[string]string{
		"asha@example.com":         "asha@example.com",
		"  Asha.Rao@Example.COM  ": "asha.rao@example.com",
		"asha+rent@example.co.in":  "asha+rent@example.co.in",
	}
	for in, want := range accepted {
		got, ok := Email(in)
		if !ok || got != want {
			t.Errorf("Email(%q) = %q, %v; want %q, true", in, got, ok, want)
		}
	}
	refused := []string{
		"",
		"asha",
		"asha@example",
		"<asha@example.com>",
		"asha<asha@example.com>",
		"asha(home)@example.com",
		"asha@example.com(home)",
		`"asha"@example.com`,
		"asha@example.com,ravi@example.com",
		"asha @example.com",
	}
	for _, in := range refused {
		if got, ok := Email(in); ok {
			t.Errorf("Email(%q) was accepted as %q", in, got)
		}
	}
}
