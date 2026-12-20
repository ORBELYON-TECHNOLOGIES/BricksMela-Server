// Package testsupport gives integration tests a real, freshly migrated
// PostgreSQL + PostGIS database and an in-process Redis. It is imported only
// by _test.go files; production code never depends on it.
//
// Set BM_TEST_DATABASE_URL to a server where the user may create databases,
// for example postgres://postgres@127.0.0.1:54329/postgres. Without it the
// database tests are skipped and say so.
package testsupport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/platform/jobs"
	"bricksmela/backend/internal/platform/kv"
	"bricksmela/backend/migrations"
)

var (
	templateOnce sync.Once
	templateErr  error
	templateName = "bm_tpl_" + migrationsHash()
)

// migrationsHash names the template after the migrations it holds, so test
// processes running in parallel share it safely and a changed migration
// builds a new one.
func migrationsHash() string {
	h := sha256.New()
	entries, _ := fs.ReadDir(migrations.FS, ".")
	for _, e := range entries {
		b, _ := fs.ReadFile(migrations.FS, e.Name())
		h.Write([]byte(e.Name()))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// DB returns a pool on a new database cloned from a migrated template, and
// drops it when the test ends.
func DB(t testing.TB) *pgxpool.Pool {
	t.Helper()
	base := os.Getenv("BM_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("BM_TEST_DATABASE_URL not set: database test skipped")
	}
	ctx := context.Background()
	templateOnce.Do(func() { templateErr = buildTemplate(ctx, base) })
	if templateErr != nil {
		t.Fatalf("template database: %v", templateErr)
	}
	name := "bm_t_" + strings.ReplaceAll(ids.New(), "-", "")[:20]
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer admin.Close(ctx)
	if _, err := admin.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, templateName)); err != nil {
		t.Fatalf("create database: %v", err)
	}
	pool, err := db.Open(ctx, withDB(base, name), 8, captureSQL, asRole)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		c, err := pgx.Connect(context.Background(), base)
		if err == nil {
			_, _ = c.Exec(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
			_ = c.Close(context.Background())
		}
	})
	return pool
}

func buildTemplate(ctx context.Context, base string) error {
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		return err
	}
	defer admin.Close(ctx)
	// One process builds the template at a time (packages test in parallel).
	if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock(424242)"); err != nil {
		return err
	}
	defer func() { _, _ = admin.Exec(context.Background(), "SELECT pg_advisory_unlock(424242)") }()
	var exists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", templateName).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	// Built under a temporary name and renamed when complete, so a failed
	// build never leaves a half-migrated template behind.
	building := templateName + "_building"
	if _, err := admin.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", building)); err != nil {
		return err
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+building); err != nil {
		return err
	}
	pool, err := db.Open(ctx, withDB(base, building), 4)
	if err != nil {
		return err
	}
	err = db.Migrate(ctx, pool)
	if err == nil {
		err = jobs.Migrate(ctx, pool)
	}
	pool.Close()
	if err != nil {
		return err
	}
	_, err = admin.Exec(ctx, fmt.Sprintf("ALTER DATABASE %s RENAME TO %s", building, templateName))
	return err
}

func withDB(base, name string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	u.Path = "/" + name
	return u.String()
}

// Redis returns a Store on an in-process Redis server with a controllable clock.
func Redis(t testing.TB, now func() time.Time) (*kv.Store, *miniredis.Miniredis) {
	t.Helper()
	m := miniredis.RunT(t)
	// Absolute expiries (daily limits end at IST midnight) are judged by
	// miniredis's own clock: it must read the test clock, not the wall clock.
	m.SetTime(now())
	opt := &redis.Options{Addr: m.Addr()}
	kv.Tune(opt) // the production timeouts
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	return kv.New(rdb, now), m
}

// RoleEnv names the environment variable that makes every test pool work as
// a PostgreSQL role other than the one in BM_TEST_DATABASE_URL: set it to
// db.AppRole to run tests the way production runs, as the role that owns
// nothing. The server checks every statement against that role's
// privileges, exactly as for a login as that role.
const RoleEnv = "BM_TEST_DATABASE_ROLE"

func asRole(cfg *pgxpool.Config) {
	if role := os.Getenv(RoleEnv); role != "" {
		cfg.ConnConfig.RuntimeParams["role"] = role
	}
}

// captureSQL records every distinct statement the application runs to the
// file named by BM_SQL_CAPTURE (one JSON string per line), for the query
// plan audit (TestQueryPlans). Off unless that variable is set.
func captureSQL(cfg *pgxpool.Config) {
	path := os.Getenv("BM_SQL_CAPTURE")
	if path == "" {
		return
	}
	cfg.ConnConfig.Tracer = &sqlRecorder{path: path}
}

type sqlRecorder struct {
	path string
}

var (
	recordedSQL sync.Map
	recordMu    sync.Mutex
)

func (r *sqlRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	sql := strings.TrimSpace(data.SQL)
	if sql == "" || strings.Contains(sql, "river_") || strings.HasPrefix(sql, "--") {
		return ctx
	}
	if _, seen := recordedSQL.LoadOrStore(sql, true); seen {
		return ctx
	}
	line, _ := json.Marshal(sql)
	recordMu.Lock()
	defer recordMu.Unlock()
	f, err := os.OpenFile(r.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
	}
	return ctx
}

func (*sqlRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
