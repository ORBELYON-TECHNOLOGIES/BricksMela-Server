// Package ids makes the identifiers of section 23: time-ordered UUIDv7 that
// are safe for merging and sharding and never leak counts.
package ids

import "github.com/google/uuid"

// New returns a new UUIDv7.
func New() string { return uuid.Must(uuid.NewV7()).String() }

// Valid reports whether s is a UUID in canonical form, so malformed IDs are
// refused before they reach the database.
func Valid(s string) bool {
	if len(s) != 36 {
		return false
	}
	_, err := uuid.Parse(s)
	return err == nil
}
