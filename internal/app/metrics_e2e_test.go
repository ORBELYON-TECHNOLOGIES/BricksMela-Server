package app_test

import (
	"net/http"
	"strings"
	"testing"

	"bricksmela/backend/internal/apptest"
)

// TestEndpointMetrics covers OBS-01: every endpoint is counted under its
// route pattern, and the WAL archive age is reported for the DR-01 alert.
func TestEndpointMetrics(t *testing.T) {
	e := apptest.New(t)
	c := e.Client("/v1")
	c.Do(http.MethodGet, "/config", nil, "").Must(t, http.StatusOK)
	c.Do(http.MethodGet, "/listings/not-an-id", nil, "")
	var out strings.Builder
	e.App.Metrics.Write(&out)
	text := out.String()
	for _, want := range []string{
		`bm_http_requests_total{method="GET",route="/v1/config",status="2xx"} 1`,
		`bm_http_requests_total{method="GET",route="/v1/listings/{id}",status="4xx"} 1`,
		// The test server does not archive WAL: the alert must see "never".
		"bm_postgres_wal_archive_age_seconds -1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %s\n%s", want, text)
		}
	}
}
