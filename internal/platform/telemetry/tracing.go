package telemetry

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// SetupTracing sends traces to an OTLP/HTTP endpoint (Jaeger v2, for
// example http://jaeger:4318). Every span is exported. Which traces are kept
// (10% of requests, every error and every slow request, OBS-01) is decided
// by Jaeger's tail sampling, because only the end of a request shows whether
// it failed or was slow. Without an endpoint tracing is off. Spans carry
// routes and status codes only, never personal data (SEC-12).
func SetupTracing(ctx context.Context, endpoint, service, version string) (func(context.Context) error, error) {
	if endpoint == "" {
		return func(context.Context) error { return nil }, nil
	}
	exp, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(endpoint+"/v1/traces"))
	if err != nil {
		return nil, err
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(
		attribute.String("service.name", service), attribute.String("service.version", version)))
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(2*time.Second), sdktrace.WithMaxQueueSize(8192)),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	return tp.Shutdown, nil
}

type originalKey struct{}

// scrubbed is the request as the tracer sees it: the path without its query
// (it may hold a search phrase) and without client addresses, so spans carry
// no personal data (PRIV-09). The real request travels in the context.
func scrubbed(r *http.Request) *http.Request {
	c := r.WithContext(context.WithValue(r.Context(), originalKey{}, r))
	u := *r.URL
	u.RawQuery, u.ForceQuery = "", false
	c.URL = &u
	c.RequestURI = u.Path
	c.RemoteAddr = ""
	c.Header = r.Header.Clone()
	for _, h := range []string{"X-Forwarded-For", "X-Real-Ip", "Cf-Connecting-Ip", "Forwarded", "True-Client-Ip", "Authorization", "Cookie"} {
		c.Header.Del(h)
	}
	return c
}

// Middleware traces each request under its route pattern, and records its
// metrics in m.
func Middleware(m *Metrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		measured := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Back to the real request, now carrying the span.
			if orig, ok := r.Context().Value(originalKey{}).(*http.Request); ok {
				r = orig.WithContext(r.Context())
			}
			start := time.Now()
			sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(sw, r)
			route := ""
			if rc := chi.RouteContext(r.Context()); rc != nil {
				route = rc.RoutePattern()
			}
			if m != nil {
				class := statusClass(sw.status)
				if sw.off {
					class = classOff
				}
				m.observe(r.Method, route, class, time.Since(start))
			}
			if span := trace.SpanFromContext(r.Context()); span.IsRecording() && route != "" {
				span.SetName(MethodLabel(r.Method) + " " + route)
				span.SetAttributes(attribute.String("http.route", route))
			}
		})
		traced := otelhttp.NewHandler(measured, "http",
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return MethodLabel(r.Method) }),
			otelhttp.WithFilter(func(r *http.Request) bool { return r.URL.Path != "/healthz" && r.URL.Path != "/readyz" }))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			traced.ServeHTTP(w, scrubbed(r))
		})
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
	// off is set when the answer is a decision and not a fault.
	off bool
}

// SwitchedOff marks the answer as one of a service that is not connected on
// this server or is switched off (apperr.Error.SwitchedOff): it is counted
// under the status "off", not among the server errors.
func (s *statusWriter) SwitchedOff() { s.off = true }

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }
