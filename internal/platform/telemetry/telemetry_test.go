package telemetry

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestMetricsAndTraces(t *testing.T) {
	spans := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer otel.SetTracerProvider(prev)

	m := NewMetrics()
	r := chi.NewRouter()
	r.Use(Middleware(m))
	seenQuery, seenIP := map[string]string{}, map[string]string{}
	r.Get("/v1/listings/{id}", func(w http.ResponseWriter, r *http.Request) {
		// The handler still gets the real request.
		id := chi.URLParam(r, "id")
		seenQuery[id], seenIP[id] = r.URL.Query().Get("q"), r.Header.Get("Cf-Connecting-Ip")
		w.WriteHeader(http.StatusOK)
	})
	r.Get("/v1/fail", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })

	for _, path := range []string{"/v1/listings/abc?q=salt+lake+asha%40mail.com", "/v1/listings/def", "/v1/fail", "/nowhere"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Cf-Connecting-Ip", "203.0.113.9")
		req.Header.Set("Authorization", "Bearer secret-token")
		r.ServeHTTP(httptest.NewRecorder(), req)
	}
	if seenQuery["abc"] != "salt lake asha@mail.com" || seenIP["abc"] != "203.0.113.9" {
		t.Fatalf("the handler lost the real request: %q %q", seenQuery["abc"], seenIP["abc"])
	}

	var out strings.Builder
	m.Write(&out)
	text := out.String()
	for _, want := range []string{
		`bm_http_requests_total{method="GET",route="/v1/listings/{id}",status="2xx"} 2`,
		`bm_http_requests_total{method="GET",route="/v1/fail",status="5xx"} 1`,
		`bm_http_requests_total{method="GET",route="unmatched",status="4xx"} 1`,
		`bm_http_request_duration_seconds_count{method="GET",route="/v1/listings/{id}",status="2xx"} 2`,
		`le="+Inf"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics lack %s\n%s", want, text)
		}
	}
	if strings.Contains(text, "abc") || strings.Contains(text, "salt") {
		t.Fatal("metrics carry request values")
	}

	got := spans.GetSpans()
	if len(got) != 4 {
		t.Fatalf("spans: %d", len(got))
	}
	if got[0].Name != "GET /v1/listings/{id}" {
		t.Fatalf("span name %q", got[0].Name)
	}
	for _, s := range got {
		for _, a := range s.Attributes {
			v := a.Value.String()
			for _, leak := range []string{"salt", "asha", "203.0.113.9", "secret-token"} {
				if strings.Contains(v, leak) {
					t.Fatalf("span %q attribute %s=%q carries %q", s.Name, a.Key, v, leak)
				}
			}
		}
	}
}

// TestMethodsOutsideHTTPShareOneSeries covers requests whose method is a
// word of the client's own: they are counted together as OTHER, so a client
// sending a new word with every request cannot grow the metrics without end.
func TestMethodsOutsideHTTPShareOneSeries(t *testing.T) {
	m := NewMetrics()
	for i := range 500 {
		m.Observe(fmt.Sprintf("X%d", i), "", http.StatusMethodNotAllowed, time.Millisecond)
	}
	m.Observe(http.MethodGet, "/v1/config", http.StatusOK, time.Millisecond)
	if n := len(m.series); n != 2 {
		t.Fatalf("%d series, want one for OTHER and one for GET", n)
	}
	var out strings.Builder
	m.Write(&out)
	if !strings.Contains(out.String(), `method="OTHER"`) || strings.Contains(out.String(), `method="X1"`) {
		t.Fatalf("metrics: %s", out.String())
	}
}
