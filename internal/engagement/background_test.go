package engagement

import (
	"context"
	"testing"
)

// Recently viewed is written in the background, at most viewSlots writes at
// a time: when they are all busy, further views start nothing. The service
// here has no database, so a write that did start would stop the test.
func TestRememberViewIsBounded(t *testing.T) {
	for range cap(viewSlots) {
		viewSlots <- struct{}{}
	}
	defer func() {
		for range cap(viewSlots) {
			<-viewSlots
		}
	}()
	s := &Service{}
	for range 10000 {
		s.rememberView(context.Background(), "user", "listing")
	}
	if len(viewSlots) != cap(viewSlots) {
		t.Fatalf("slots in use: %d of %d", len(viewSlots), cap(viewSlots))
	}
}
