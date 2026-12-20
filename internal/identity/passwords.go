package identity

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// AUTH-02 asks for an offline list of 100,000 common or breached passwords.
// The operator supplies it as a file (one password per line, for example the
// NCSC "100k most used passwords" list) through BM_PASSWORD_DENYLIST_FILE;
// the built-in list below covers the most common ones of 8 characters or
// more, plus simple patterns, so a weak password is refused even without it.
var builtin = []string{
	"password", "password1", "password12", "password123", "password@123", "passw0rd", "p@ssw0rd", "p@ssword",
	"12345678", "123456789", "1234567890", "0123456789", "87654321", "987654321", "11111111", "00000000",
	"88888888", "12341234", "11223344", "123123123", "1q2w3e4r", "1q2w3e4r5t", "1qaz2wsx", "zaq12wsx",
	"qwertyuiop", "qwerty123", "qwerty12", "qwerty1234", "asdfghjkl", "zxcvbnm1", "abcd1234", "abc12345",
	"abcdefgh", "iloveyou", "iloveyou1", "sunshine", "princess", "football", "baseball", "superman",
	"starwars", "trustno1", "welcome1", "welcome123", "letmein1", "master123", "michael1", "computer",
	"jennifer", "whatever", "dragon123", "monkey123", "shadow123", "admin123", "admin@123", "administrator",
	"changeme", "secret123", "india123", "india@123", "indian123", "bharat123", "krishna1", "krishna123",
	"omsairam", "sairam123", "ganesh123", "hanuman1", "jaishreeram", "sachin123", "bricksmela", "bricksmela1",
	"bricksmela123", "orbelyon", "letmein123", "qazwsxedc", "1qazxsw2", "q1w2e3r4", "q1w2e3r4t5", "passport",
	"football1", "liverpool", "chelsea1", "manchester", "cricket1", "mumbai123", "delhi123", "kolkata1",
	"bangalore", "hyderabad", "chennai1", "loveyou1", "mypassword", "newpassword", "test1234", "testtest",
}

var (
	denyMu  sync.RWMutex
	denySet = builtinSet()
)

func builtinSet() map[string]struct{} {
	m := make(map[string]struct{}, len(builtin))
	for _, p := range builtin {
		m[p] = struct{}{}
	}
	return m
}

// LoadDenylist adds the operator's password list (one per line) to the
// built-in one. It runs at startup: a file that cannot be read stops the
// server instead of silently weakening the password check.
func LoadDenylist(path string) (int, error) {
	if path == "" {
		return 0, nil
	}
	f, err := os.Open(filepath.Clean(path)) // #nosec G304 G703 -- path set by the operator in BM_PASSWORD_DENYLIST_FILE
	if err != nil {
		return 0, fmt.Errorf("password list: %w", err)
	}
	defer f.Close()
	m := builtinSet()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if p := strings.ToLower(strings.TrimSpace(sc.Text())); len(p) >= 8 {
			m[p] = struct{}{}
		}
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("password list: %w", err)
	}
	denyMu.Lock()
	denySet = m
	denyMu.Unlock()
	return len(m), nil
}

// commonPassword reports a listed password or a trivial pattern (one
// repeated character, or a run of consecutive digits or letters).
func commonPassword(lower string) bool {
	denyMu.RLock()
	_, listed := denySet[lower]
	denyMu.RUnlock()
	if listed {
		return true
	}
	same, up, down := true, true, true
	for i := 1; i < len(lower); i++ {
		if lower[i] != lower[0] {
			same = false
		}
		if lower[i] != lower[i-1]+1 {
			up = false
		}
		if lower[i] != lower[i-1]-1 {
			down = false
		}
	}
	return same || up || down
}
