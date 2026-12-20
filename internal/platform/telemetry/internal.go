package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"runtime/metrics"
	"time"
)

// InternalHandler serves /metrics and the Go profiles. It is for the internal
// port only (section 32): never routed from the public proxy.
func InternalHandler(m *Metrics) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", m)
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

// ServeInternal serves InternalHandler on addr until ctx ends. A port that
// cannot be opened is logged, not fatal: the service still takes traffic,
// and the missing scrape raises its own alert.
func ServeInternal(ctx context.Context, addr string, m *Metrics) {
	// No write timeout: a CPU profile streams for as long as it was asked to.
	srv := &http.Server{Addr: addr, Handler: InternalHandler(m), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("internal metrics port stopped", "addr", addr, "err", err)
		}
	}()
	go func() {
		<-ctx.Done()
		// ctx has ended; the shutdown gets its own five seconds.
		stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()
}

// Runtime adds the Go runtime's own figures: goroutines (a leak shows as a
// line that only rises), live heap, memory held from the system, and the CPU
// time spent collecting garbage. They are read without stopping the program.
func (m *Metrics) Runtime() {
	for _, g := range []struct{ name, help, source string }{
		{"bm_go_goroutines", "Goroutines that exist now.", "/sched/goroutines:goroutines"},
		{"bm_go_heap_live_bytes", "Bytes of live and not yet collected heap objects.", "/memory/classes/heap/objects:bytes"},
		{"bm_go_memory_total_bytes", "Bytes of memory the Go runtime holds from the system.", "/memory/classes/total:bytes"},
		{"bm_go_gc_cycles_total", "Completed garbage collections.", "/gc/cycles/total:gc-cycles"},
		{"bm_go_gc_cpu_seconds_total", "CPU seconds spent collecting garbage.", "/cpu/classes/gc/total:cpu-seconds"},
	} {
		m.Gauge(g.name, g.help, func() (float64, bool) {
			s := []metrics.Sample{{Name: g.source}}
			metrics.Read(s)
			switch s[0].Value.Kind() {
			case metrics.KindUint64:
				return float64(s[0].Value.Uint64()), true
			case metrics.KindFloat64:
				return s[0].Value.Float64(), true
			}
			return 0, false
		})
	}
}
