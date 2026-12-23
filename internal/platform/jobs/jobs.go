// Package jobs is background work on River (section 19.6): jobs are inserted
// in the same database transaction as the data they follow, so a payment and
// its follow-up can never get out of step (this is the outbox).
package jobs

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"

	"bricksmela/backend/internal/platform/db"
)

// Migrate applies River's own schema migrations. It runs as the owner of
// the schema, like the application's migrations.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	m, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return fmt.Errorf("jobs: migrator: %w", err)
	}
	if _, err := m.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("jobs: migrate: %w", err)
	}
	// The worker connects as the application's role (migration 00020), which
	// owns nothing. River rebuilds the job table's indexes every night
	// (REINDEX INDEX CONCURRENTLY); MAINTAIN on that one table (PostgreSQL 17
	// and later) allows exactly that, and no change to the table itself.
	if _, err := pool.Exec(ctx, `DO $$
		BEGIN
			IF current_setting('server_version_num')::int >= 170000
				AND EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '`+db.AppRole+`') THEN
				EXECUTE 'GRANT MAINTAIN ON TABLE river_job TO `+db.AppRole+`';
			END IF;
		END $$`); err != nil {
		return fmt.Errorf("jobs: grant: %w", err)
	}
	return nil
}

// Queue names. Push and email are latency-sensitive (TAG-03: push hand-off
// within 500 ms); photos and exports are heavy and isolated.
const (
	QueueUrgent  = "urgent"
	QueueDefault = river.QueueDefault
	QueueHeavy   = "heavy"
)

// logger gives River the service's JSON log format (its default is plain
// text), at warning and above: a failed attempt, a job that panicked or ran
// out of time, a job given up after its last attempt.
func logger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn})).With("component", "jobs")
}

// Inserter adds jobs inside a caller's transaction.
type Inserter interface {
	InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) error
	Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) error
}

// Client wraps a River client.
type Client struct {
	c *river.Client[pgx.Tx]
}

// NewInsertOnly makes a client for the API, which only adds jobs.
func NewInsertOnly(pool *pgxpool.Pool) (*Client, error) {
	c, err := river.NewClient(riverpgxv5.New(pool), &river.Config{Logger: logger()})
	if err != nil {
		return nil, err
	}
	return &Client{c: c}, nil
}

// StopGrace is how long running jobs may take to finish when the worker
// stops. The worker's stop_grace_period in the compose file is longer.
const StopGrace = 30 * time.Second

// NewWorker makes a client that also works the queues (the worker program).
func NewWorker(pool *pgxpool.Pool, workers *river.Workers, periodic []*river.PeriodicJob) (*Client, error) {
	c, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues: map[string]river.QueueConfig{
			QueueUrgent:  {MaxWorkers: 32},
			QueueDefault: {MaxWorkers: 16},
			QueueHeavy:   {MaxWorkers: 2},
		},
		Workers:      workers,
		PeriodicJobs: periodic,
		Logger:       logger(),
		// On a stop (a deploy, a restart) jobs that are running get this
		// long to finish before they are cancelled. Without it River
		// cancels them at once, and a message or a gateway call that was
		// already accepted is made again when the job is retried.
		SoftStopTimeout: StopGrace,
	})
	if err != nil {
		return nil, err
	}
	return &Client{c: c}, nil
}

// InsertTx queues a job in the transaction tx: the job exists only if tx
// commits.
func (j *Client) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) error {
	_, err := j.c.InsertTx(ctx, tx, args, opts)
	return err
}

// Insert queues a job outside a transaction.
func (j *Client) Insert(ctx context.Context, args river.JobArgs, opts *river.InsertOpts) error {
	_, err := j.c.Insert(ctx, args, opts)
	return err
}

// Start begins working the queues.
func (j *Client) Start(ctx context.Context) error { return j.c.Start(ctx) }

// Stop lets the jobs in progress finish, then stops working the queues.
func (j *Client) Stop(ctx context.Context) error { return j.c.Stop(ctx) }

// River exposes the underlying client for the worker program.
func (j *Client) River() *river.Client[pgx.Tx] { return j.c }
