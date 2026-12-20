package identity

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDenylist(t *testing.T) {
	if !commonPassword("password123") || !commonPassword("12345678") || !commonPassword("abcdefgh") {
		t.Fatal("built-in list or patterns not applied")
	}
	if commonPassword("saffron-harbour-42") {
		t.Fatal("a strong password was refused")
	}
	if _, err := LoadDenylist(filepath.Join(t.TempDir(), "missing.txt")); err == nil {
		t.Fatal("a missing list must stop the server, not weaken the check")
	}
	p := filepath.Join(t.TempDir(), "list.txt")
	if err := os.WriteFile(p, []byte("Monsoon2026\nshort\nkolkata@789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := LoadDenylist(p)
	if err != nil || n != len(builtin)+2 {
		t.Fatalf("loaded %d, %v", n, err)
	}
	t.Cleanup(func() { denySet = builtinSet() })
	if !commonPassword("monsoon2026") || !commonPassword("kolkata@789") || commonPassword("short") {
		t.Fatal("the operator's list was not applied")
	}
	if !commonPassword("password123") {
		t.Fatal("the built-in list was lost")
	}
}
