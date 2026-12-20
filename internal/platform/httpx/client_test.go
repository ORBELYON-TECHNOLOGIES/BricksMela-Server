package httpx

import "testing"

// TestClientNetwork covers the address rate limits count by (section 29.1):
// an IPv4 address as it is, and the /64 of an IPv6 address, because one
// subscriber holds a whole /64 and could otherwise use a new address, and a
// new budget, for every request.
func TestClientNetwork(t *testing.T) {
	for ip, want := range map[string]string{
		"203.0.113.7":                 "203.0.113.7",
		"2001:db8:12:34:aaaa:bbbb::1": "2001:db8:12:34::",
		"2001:db8:12:34:ffff:1:2:3":   "2001:db8:12:34::",
		"2001:db8:12:35::1":           "2001:db8:12:35::",
		"::ffff:203.0.113.7":          "203.0.113.7",
		"fe80::1%eth0":                "fe80::",
		"":                            "",
		"not an address":              "not an address",
		"bad:address:zz":              "bad:address:zz",
	} {
		if got := (Client{IP: ip}).Network(); got != want {
			t.Errorf("Network(%q) = %q, want %q", ip, got, want)
		}
	}
}
