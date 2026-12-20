package app_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/platform/settings"
	"bricksmela/backend/internal/providers/messaging"
)

// turnstileAnswer stands in for Cloudflare's siteverify endpoint.
type turnstileAnswer string

func (a turnstileAnswer) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader([]byte(a))), Header: http.Header{}}, nil
}

// TestScrapingProtection covers ACCESS-04: listing reads are limited per
// endpoint in a sliding 5-minute window by device, account and network;
// a block answers 429 with Retry-After, grows with each block, is flagged for
// staff; a network without any device ID (a script) is limited at the base
// rate and recovers through a Turnstile challenge.
func TestScrapingProtection(t *testing.T) {
	e := apptest.New(t)
	e.Set(settings.RateScrape, 20)
	search := func(c *apptest.Client) *apptest.Response {
		return c.Do(http.MethodGet, "/listings/search?placeId=state:west-bengal", nil, "")
	}
	burst := func(c *apptest.Client, n int) {
		t.Helper()
		for i := range n {
			if r := search(c); r.Status != http.StatusOK {
				t.Fatalf("request %d of %d: %d %s", i+1, n, r.Status, r.Raw)
			}
		}
	}
	retry := func(r *apptest.Response) string {
		t.Helper()
		if r.Status != http.StatusTooManyRequests {
			t.Fatalf("not blocked: %d %s", r.Status, r.Raw)
		}
		return r.Header.Get("Retry-After")
	}

	// A device: 20 reads in 5 minutes, then blocked for 5 minutes.
	guest := e.Client("/v1")
	burst(guest, 20)
	if r := search(guest); r.Code() != "RATE_LIMITED" || retry(r) != "300" {
		t.Fatalf("first block: %s %v", r.Raw, r.Header)
	}
	e.Advance(4 * time.Minute)
	retry(search(guest))
	// Another device is not affected.
	burst(e.Client("/v1"), 5)
	// After the wait the window has moved on; a second block lasts twice as long.
	e.Advance(2 * time.Minute)
	burst(guest, 20)
	if r := search(guest); retry(r) != "600" {
		t.Fatalf("second block should be 10 minutes: %v", r.Header)
	}

	// The sliding window: 10 reads now and 10 three minutes later fill it;
	// two minutes after that the first 10 have left it.
	slider := e.Client("/v1")
	burst(slider, 10)
	e.Advance(3 * time.Minute)
	burst(slider, 10)
	retry(search(slider))
	e.Advance(2*time.Minute + time.Second)
	// Blocked for 5 minutes from the block, even though the window moved.
	retry(search(slider))

	// Listing details are counted separately, and unknown IDs count too.
	reader := e.Client("/v1")
	for range 20 {
		if r := reader.Do(http.MethodGet, "/listings/"+uuid.NewString(), nil, ""); r.Status != http.StatusNotFound {
			t.Fatalf("details: %d %s", r.Status, r.Raw)
		}
	}
	retry(reader.Do(http.MethodGet, "/listings/"+uuid.NewString(), nil, ""))
	burst(reader, 3) // search still allowed for this device

	// A signed-in account is limited as an account.
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	burst(tenant, 20)
	retry(search(tenant))

	// A script that sends no device ID: blocked within the base limit, as a
	// network; a passed Turnstile challenge lets that network continue.
	script := e.Client("/v1")
	script.Device = ""
	burst(script, 20)
	if r := search(script); r.Code() != "CHALLENGE_REQUIRED" {
		t.Fatalf("script: %s", r.Raw)
	}
	challenge := func() *apptest.Response {
		return script.Do(http.MethodPost, "/challenge", map[string]string{"token": "cf-token"}, "")
	}
	if r := challenge(); r.Status != http.StatusServiceUnavailable {
		t.Fatalf("challenge without Turnstile set up: %s", r.Raw)
	}
	e.App.D.Turnstile = &messaging.Turnstile{Secret: "s", Client: &http.Client{Transport: turnstileAnswer(`{"success":false}`)}}
	if r := challenge(); r.Status != http.StatusForbidden {
		t.Fatalf("failed challenge: %s", r.Raw)
	}
	retry(search(script))
	e.App.D.Turnstile = &messaging.Turnstile{Secret: "s", Client: &http.Client{Transport: turnstileAnswer(`{"success":true}`)}}
	challenge().Must(t, http.StatusNoContent)
	burst(script, 5)
	e.App.D.Turnstile = nil

	// Staff see every block: accounts by name, devices and networks hashed.
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	var flags *apptest.Response
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		flags = super.c.Do(http.MethodGet, "/security/flags", nil, "").Must(t, http.StatusOK)
		if len(flags.Body["items"].([]any)) >= 5 {
			break
		}
	}
	kinds := map[string]int{}
	for _, it := range flags.Body["items"].([]any) {
		f := it.(map[string]any)
		kinds[f["kind"].(string)]++
		if f["kind"] == "account" && f["email"] != "tina@example.com" {
			t.Errorf("account flag: %v", f)
		}
		if f["kind"] == "device" && f["blocks"].(float64) == 2 && f["endpoint"] != "search" {
			t.Errorf("device flag: %v", f)
		}
	}
	if kinds["account"] != 1 || kinds["network"] != 1 || kinds["device"] != 3 {
		t.Fatalf("flags by kind: %v (%s)", kinds, flags.Raw)
	}
	viewer := staff(t, e, "mod@bricksmela.com", "Mita Bose", false, map[string][]string{"moderation": {"view"}})
	if r := viewer.c.Do(http.MethodGet, "/security/flags", nil, ""); r.Status != http.StatusForbidden {
		t.Fatalf("flags without user permission: %s", r.Raw)
	}
}

// TestZeroResultReport covers SEARCH-17: places where searches found
// nothing, with how many had filters, for staff to add localities and aliases.
func TestZeroResultReport(t *testing.T) {
	e := apptest.New(t)
	seedPlace(t, e)
	tenant := signUp(t, e, "tenant", "tina@example.com", "Tina Paul")
	for _, q := range []string{"placeId=pin:700091", "placeId=pin:700091&category=pg", "placeId=pin:700091&bhk=bhk2",
		"placeId=loc:01936b2f-0000-7000-8000-00000000a001"} {
		tenant.Do(http.MethodGet, "/listings/search?"+q, nil, "").Must(t, http.StatusOK)
	}
	e.App.D.Recorder.Flush(context.Background())
	super := staff(t, e, "owner@bricksmela.com", "Owner Admin", true, nil)
	r := super.c.Do(http.MethodGet, "/search/zero-results?days=7", nil, "").Must(t, http.StatusOK)
	items := r.Body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("zero-result places: %s", r.Raw)
	}
	top := items[0].(map[string]any)
	if top["placeId"] != "pin:700091" || top["kind"] != "pincode" || top["zeroResults"].(float64) != 3 ||
		top["withFilters"].(float64) != 2 || top["searches"].(float64) != 3 || top["state"] != "West Bengal" {
		t.Fatalf("top place: %v", top)
	}
	if second := items[1].(map[string]any); second["name"] != "Salt Lake" || second["kind"] != "locality" {
		t.Fatalf("second place: %v", second)
	}
	for _, bad := range []string{"0", "91", "x"} {
		if r := super.c.Do(http.MethodGet, "/search/zero-results?days="+bad, nil, ""); r.Code() != "VALIDATION_ERROR" {
			t.Errorf("days=%s: %s", bad, r.Raw)
		}
	}
	viewer := staff(t, e, "mod@bricksmela.com", "Mita Bose", false, map[string][]string{"moderation": {"view"}})
	if r := viewer.c.Do(http.MethodGet, "/search/zero-results", nil, ""); r.Status != http.StatusForbidden {
		t.Fatalf("report without dashboard permission: %s", r.Raw)
	}
}
