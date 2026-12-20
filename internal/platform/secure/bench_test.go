package secure

import (
	"strings"
	"testing"
)

func benchCipher(b *testing.B) *Cipher {
	b.Helper()
	c, err := NewCipher([]byte(strings.Repeat("f", 32)), []byte(strings.Repeat("i", 32)))
	if err != nil {
		b.Fatal(err)
	}
	return c
}

// BenchmarkIndex: the keyed hash taken of a device and a network on every
// guarded read (scraping protection), and of a number on every lookup.
func BenchmarkIndex(b *testing.B) {
	c := benchCipher(b)
	b.ReportAllocs()
	for b.Loop() {
		_ = c.Index("guard:device", "0123456789abcdef")
	}
}

func BenchmarkSealOpen(b *testing.B) {
	c := benchCipher(b)
	b.ReportAllocs()
	for b.Loop() {
		sealed := c.Seal("+919876543210", "phone:01936b2f-0000-7000-8000-000000000001")
		if _, err := c.Open(sealed, "phone:01936b2f-0000-7000-8000-000000000001"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTokenHash(b *testing.B) {
	t := Token(32)
	b.ReportAllocs()
	for b.Loop() {
		_ = TokenHash(t)
	}
}
