package core

import (
	"context"
	"testing"
	"time"
)

// A blocked request records its flag in the background, at most flagSlots
// writes at a time: a flood of refused requests starts nothing more. The
// dependencies here have no database, so a write that did start would stop
// the test.
func TestFlagIsBounded(t *testing.T) {
	for range cap(flagSlots) {
		flagSlots <- struct{}{}
	}
	defer func() {
		for range cap(flagSlots) {
			<-flagSlots
		}
	}()
	d := &Deps{Now: time.Now}
	for range 10000 {
		d.flag(context.Background(), guardSubject{key: "n0:abc", kind: "network"}, "details")
	}
	if len(flagSlots) != cap(flagSlots) {
		t.Fatalf("slots in use: %d of %d", len(flagSlots), cap(flagSlots))
	}
}
