package app

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"bricksmela/backend/internal/platform/breaker"
)

// gauges adds what the alerts of section 32 read at each scrape: the Go
// runtime, the database pool and the job queue. They are the same in the
// API and in the worker.
func (a *App) gauges() {
	a.Metrics.Runtime()
	pool := a.D.Pool
	for _, g := range []struct {
		name, help string
		read       func(*pgxpool.Stat) float64
	}{
		{"bm_db_pool_connections_max", "Size of the database pool.", func(s *pgxpool.Stat) float64 { return float64(s.MaxConns()) }},
		{"bm_db_pool_connections_in_use", "Database connections running a request's query now.", func(s *pgxpool.Stat) float64 { return float64(s.AcquiredConns()) }},
		{"bm_db_pool_connections_idle", "Open database connections waiting for work.", func(s *pgxpool.Stat) float64 { return float64(s.IdleConns()) }},
		{"bm_db_pool_waits_total", "Times a query had to wait because every connection was in use.", func(s *pgxpool.Stat) float64 { return float64(s.EmptyAcquireCount()) }},
		{"bm_db_pool_wait_seconds_total", "Seconds queries spent waiting for a free connection.", func(s *pgxpool.Stat) float64 { return s.EmptyAcquireWaitTime().Seconds() }},
		{"bm_db_pool_waits_cancelled_total", "Queries given up while waiting for a connection.", func(s *pgxpool.Stat) float64 { return float64(s.CanceledAcquireCount()) }},
	} {
		a.Metrics.Gauge(g.name, g.help, func() (float64, bool) { return g.read(pool.Stat()), true })
	}
	// The circuit breakers of the outside services (absent in a test that
	// builds its own services without them).
	if set := a.D.Breakers; set != nil {
		each := func(read func(*breaker.Breaker) float64) func() map[string]float64 {
			return func() map[string]float64 {
				out := map[string]float64{}
				for _, b := range set.All() {
					out[b.Name()] = read(b)
				}
				return out
			}
		}
		a.Metrics.Labelled("bm_provider_breaker_open", "1 while calls to the outside service are refused after repeated failures.",
			"gauge", "provider", each(func(b *breaker.Breaker) float64 {
				if b.Open() {
					return 1
				}
				return 0
			}))
		a.Metrics.Labelled("bm_provider_breaker_opened_total", "Times the breaker of the outside service opened.",
			"counter", "provider", each(func(b *breaker.Breaker) float64 { return float64(b.Opened()) }))
		a.Metrics.Labelled("bm_provider_breaker_rejected_total", "Calls refused without calling the outside service.",
			"counter", "provider", each(func(b *breaker.Breaker) float64 { return float64(b.Rejected()) }))
	}
	q := &queueStats{pool: pool}
	for _, g := range []struct {
		name, help string
		read       func(*queueStats) float64
	}{
		{"bm_jobs_waiting", "Background jobs due now and not yet started.", func(q *queueStats) float64 { return q.waiting }},
		{"bm_jobs_oldest_waiting_seconds", "Age of the oldest background job that is due and not started.", func(q *queueStats) float64 { return q.oldest }},
		{"bm_jobs_running", "Background jobs running now.", func(q *queueStats) float64 { return q.running }},
		{"bm_jobs_retrying", "Background jobs that failed and wait for another attempt.", func(q *queueStats) float64 { return q.retrying }},
		{"bm_jobs_discarded", "Background jobs that failed every attempt and were given up (kept 7 days).", func(q *queueStats) float64 { return q.discarded }},
	} {
		a.Metrics.Gauge(g.name, g.help, func() (float64, bool) {
			if !q.refresh() {
				return 0, false
			}
			return g.read(q), true
		})
	}
}

// queueStats reads the job queue once for the five gauges of one scrape.
type queueStats struct {
	pool *pgxpool.Pool
	mu   sync.Mutex
	at   time.Time
	ok   bool

	waiting, oldest, running, retrying, discarded float64
}

func (q *queueStats) refresh() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if time.Since(q.at) < 5*time.Second {
		return q.ok
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Finished jobs (the bulk of the table) are outside these states, so the
	// state index answers this without reading them.
	err := q.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE state = 'available' AND scheduled_at <= now())::float8,
			coalesce(extract(epoch FROM now() - min(scheduled_at) FILTER (WHERE state = 'available' AND scheduled_at <= now())), 0)::float8,
			count(*) FILTER (WHERE state = 'running')::float8,
			count(*) FILTER (WHERE state = 'retryable')::float8,
			count(*) FILTER (WHERE state = 'discarded')::float8
		FROM river_job WHERE state IN ('available', 'running', 'retryable', 'discarded')`).
		Scan(&q.waiting, &q.oldest, &q.running, &q.retrying, &q.discarded)
	q.at, q.ok = time.Now(), err == nil
	return q.ok
}
