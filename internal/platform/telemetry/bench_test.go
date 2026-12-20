package telemetry

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// BenchmarkObserve: every request records one observation; many requests do
// so at once.
func BenchmarkObserve(b *testing.B) {
	m := NewMetrics()
	routes := []string{"/v1/listings/search", "/v1/listings/{id}", "/v1/config", "/v1/locations/suggest"}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			m.Observe(http.MethodGet, routes[i&3], http.StatusOK, 3*time.Millisecond)
			i++
		}
	})
}

// BenchmarkMiddleware is the tracing and metrics wrapper with tracing off
// (no endpoint configured), as an API instance without Jaeger runs it.
func BenchmarkMiddleware(b *testing.B) {
	h := Middleware(NewMetrics())(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/listings/search?placeId=city:x&rentMaxPaise=2000000", nil)
	req.Header.Set("Authorization", "Bearer v4.public.token")
	req.Header.Set("CF-Connecting-IP", "203.0.113.9")
	b.ReportAllocs()
	for b.Loop() {
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
}

func BenchmarkWrite(b *testing.B) {
	m := NewMetrics()
	for _, route := range []string{"/v1/a", "/v1/b", "/v1/c", "/v1/d", "/v1/e", "/v1/f", "/v1/g", "/v1/h"} {
		for _, status := range []int{200, 404, 500} {
			m.Observe(http.MethodGet, route, status, time.Millisecond)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		m.Write(io.Discard)
	}
}
