package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bricksmela/backend/internal/platform/apperr"
)

// The benchmarks measure what every request pays before its handler runs:
// run them with `go test -run '^$' -bench . -benchmem ./internal/platform/httpx`.

type benchItem struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	City      string  `json:"city"`
	RentPaise int64   `json:"rentPaise"`
	Rating    float64 `json:"ratingAvg"`
}

func benchPage() map[string]any {
	items := make([]benchItem, 20)
	for i := range items {
		items[i] = benchItem{ID: "01936b2f-0000-7000-8000-000000000001", Name: "2 BHK near the lake", City: "Kolkata", RentPaise: 1_850_000, Rating: 4.3}
	}
	return map[string]any{"items": items, "total": 1001, "nextCursor": "eyJrIjoic25hcDphYmMiLCJvIjoyMH0"}
}

func BenchmarkMiddleware(b *testing.B) {
	h := Middleware(true, 10*time.Second)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/config", nil)
	req.Header.Set("CF-Connecting-IP", "203.0.113.9")
	req.Header.Set("X-Device-Id", "0123456789abcdef")
	req.Header.Set("X-Client-Version", "1.0.0+1")
	b.ReportAllocs()
	for b.Loop() {
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
}

func BenchmarkWriteJSON(b *testing.B) {
	page := benchPage()
	b.ReportAllocs()
	for b.Loop() {
		WriteJSON(httptest.NewRecorder(), http.StatusOK, page)
	}
}

func BenchmarkWriteError(b *testing.B) {
	req := httptest.NewRequest(http.MethodGet, "/v1/listings/x", nil)
	err := apperr.New(apperr.NotFound)
	b.ReportAllocs()
	for b.Loop() {
		WriteError(httptest.NewRecorder(), req, err)
	}
}

func BenchmarkAdmission(b *testing.B) {
	h := Admission(256, 25*time.Millisecond)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/v1/config", nil)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		w := httptest.NewRecorder()
		for pb.Next() {
			h.ServeHTTP(w, req)
		}
	})
}
