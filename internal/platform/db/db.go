// Package db opens the PostgreSQL pool and runs migrations and transactions.
// Short queries run with JIT off and prepared statements (section 22.1).
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"bricksmela/backend/migrations"
)

// AppRole is the PostgreSQL role the API and the worker connect as
// (migration 00020): it reads and writes rows and owns nothing. Migrations
// run as the owner of the schema, a different role.
const AppRole = "bricksmela_app"

// Privileged reports the role the pool works as, and whether that role can
// do more than read and write rows: a superuser, a role that may create
// roles or databases or bypass row security, or the owner of any table.
// The API and the worker should work as AppRole, which is none of these.
func Privileged(ctx context.Context, pool *pgxpool.Pool) (role string, privileged bool, err error) {
	err = pool.QueryRow(ctx, `SELECT r.rolname::text, r.rolsuper OR r.rolcreaterole OR r.rolcreatedb OR r.rolbypassrls
			OR EXISTS (SELECT 1 FROM pg_class c WHERE c.relowner = r.oid AND c.relkind IN ('r', 'p') AND c.relpersistence <> 't')
		FROM pg_roles r WHERE r.rolname = current_user`).Scan(&role, &privileged)
	return role, privileged, err
}

// Open connects a pool sized to the CPU (section 22.1) unless maxConns is set.
// Options adjust the configuration (tests attach a statement recorder).
func Open(ctx context.Context, url string, maxConns int32, options ...func(*pgxpool.Config)) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("db: invalid database URL")
	}
	if maxConns <= 0 {
		maxConns = int32(min(max(4, runtime.GOMAXPROCS(0)*4), 1000)) // #nosec G115 -- clamped to 1000
	}
	cfg.MaxConns = maxConns
	cfg.MinConns = min(2, maxConns)
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.HealthCheckPeriod = 30 * time.Second
	cfg.ConnConfig.RuntimeParams["jit"] = "off"
	// Many short concurrent requests: a parallel plan's worker start-up costs
	// more than it saves and takes CPU from other requests.
	cfg.ConnConfig.RuntimeParams["max_parallel_workers_per_gather"] = "0"
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "10000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "30000"
	for _, o := range options {
		o(cfg)
	}
	reset := &resetOnLoss{inner: cfg.ConnConfig.Tracer}
	cfg.ConnConfig.Tracer = reset
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("db: connect: %w", err)
	}
	reset.pool.Store(pool)
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db: ping: %w", err)
	}
	return pool, nil
}

// ForMigrations is the pool option for the migrate command. A migration may
// rebuild an index or rewrite a table for minutes, which the 10-second limit
// of a request would cut off half-way through a deploy. In exchange a
// statement waits at most 15 seconds for a lock: a schema change queued
// behind a long transaction makes every later query on that table queue
// behind it, so it fails instead and the operator runs it again.
func ForMigrations(cfg *pgxpool.Config) {
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "0"
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "15000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "0"
}

// Migrate applies every pending migration.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer sqlDB.Close()
	return migrateSQL(ctx, sqlDB)
}

func migrateSQL(ctx context.Context, sqlDB *sql.DB) error {
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	if err != nil {
		return fmt.Errorf("db: migrations: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("db: migrate: %w", err)
	}
	return nil
}

// MigrateTo moves the schema down to version (an operator's roll-back of a
// release, and the test that every Down works).
func MigrateTo(ctx context.Context, pool *pgxpool.Pool, version int64) error {
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer sqlDB.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	if err != nil {
		return fmt.Errorf("db: migrations: %w", err)
	}
	if _, err := provider.DownTo(ctx, version); err != nil {
		return fmt.Errorf("db: migrate down: %w", err)
	}
	return nil
}

// Querier is what repositories need: a pool or a transaction.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Tx runs fn in a transaction, committing on success and rolling back on
// any error or panic. Work registered with AfterCommit runs once the commit
// has succeeded.
func Tx(ctx context.Context, pool *pgxpool.Pool, fn func(tx pgx.Tx) error) (err error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()
	h := &hooked{Tx: tx}
	if err = fn(h); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	for _, after := range h.after {
		after()
	}
	return nil
}

// hooked is the transaction Tx hands to fn: the driver's transaction and the
// work to do once it has committed.
type hooked struct {
	pgx.Tx
	after []func()
}

// AfterCommit runs fn once tx has committed, and not at all if it is rolled
// back. It is for effects outside the database that other requests act on at
// once (a cache version, a published message): done inside the transaction
// they would be seen before the data is, and a reader in that gap would
// cache the old data under the new version. A transaction that Tx did not
// start has no commit to wait for here, so fn runs at once.
func AfterCommit(tx pgx.Tx, fn func()) {
	if h, ok := tx.(*hooked); ok {
		h.after = append(h.after, fn)
		return
	}
	fn()
}

// Strings reads a one-column result into a slice and closes rows. A read that
// fails part-way is an error, never a shorter list: the callers revoke
// sessions, suspend listings and erase accounts from these lists.
func Strings(rows pgx.Rows) ([]string, error) {
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// NotFound reports a query that found no row.
func NotFound(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// UniqueViolation reports a broken unique constraint, optionally a named one.
func UniqueViolation(err error, constraint string) bool {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23505" {
		return false
	}
	return constraint == "" || pg.ConstraintName == constraint
}
