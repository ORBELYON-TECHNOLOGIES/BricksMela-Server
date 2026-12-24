package telemetry_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bricksmela/backend/internal/platform/apperr"
	"bricksmela/backend/internal/platform/httpx"
	"bricksmela/backend/internal/platform/telemetry"
)

// wrapped stands for a middleware that puts its own writer around the one
// that counts requests.
type wrapped struct{ http.ResponseWriter }

func (w wrapped) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// A service that is not connected answers 503 like any unavailable one, and
// is counted apart from the server errors; a fault stays a server error.
func TestSwitchedOffIsNotAServerError(t *testing.T) {
	m := telemetry.NewMetrics()
	mux := http.NewServeMux()
	mux.HandleFunc("/off", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteError(wrapped{w}, r, apperr.SwitchedOff(""))
	})
	mux.HandleFunc("/fault", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteError(w, r, apperr.New(apperr.Unavailable))
	})
	h := telemetry.Middleware(m)(mux)
	for _, path := range []string{"/off", "/off", "/fault"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"UNAVAILABLE"`) {
			t.Fatalf("%s answered %d %s, want 503 UNAVAILABLE", path, rec.Code, rec.Body.String())
		}
	}
	var page strings.Builder
	m.Write(&page)
	if !strings.Contains(page.String(), `status="off"} 2`) {
		t.Errorf("two answers of a service that is not connected are not counted as off:\n%s", requests(page.String()))
	}
	if !strings.Contains(page.String(), `status="5xx"} 1`) {
		t.Errorf("the fault is not counted as one server error:\n%s", requests(page.String()))
	}
}

// requests are the lines of the page that count requests.
func requests(page string) string {
	var out []string
	for line := range strings.Lines(page) {
		if strings.HasPrefix(line, "bm_http_requests_total") {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return strings.Join(out, "\n")
}

func TestSwitchedOffKeepsItsMessage(t *testing.T) {
	if e := apperr.SwitchedOff("Not yet."); e.Message != "Not yet." || !e.SwitchedOff || e.Status() != http.StatusServiceUnavailable {
		t.Errorf("%+v", e)
	}
	if e := apperr.SwitchedOff(""); e.Message == "" || e.Code != apperr.Unavailable {
		t.Errorf("%+v", e)
	}
}
