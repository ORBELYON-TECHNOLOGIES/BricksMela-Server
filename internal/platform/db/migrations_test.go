package db_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/platform/ids"
	"bricksmela/backend/internal/testsupport"
)

// TestMigrationSessionLimits: the migrate command's connections have no
// statement limit (an index build on a large table takes minutes) and give
// up on a lock after 15 seconds; a request's connection keeps its 10 seconds.
func TestMigrationSessionLimits(t *testing.T) {
	url := os.Getenv("BM_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("BM_TEST_DATABASE_URL not set: database test skipped")
	}
	ctx := context.Background()
	show := func(options ...func(*pgxpool.Config)) (statement, lock string) {
		t.Helper()
		pool, err := db.Open(ctx, url, 2, options...)
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		if err := pool.QueryRow(ctx, `SELECT current_setting('statement_timeout'), current_setting('lock_timeout')`).Scan(&statement, &lock); err != nil {
			t.Fatal(err)
		}
		return statement, lock
	}
	if statement, lock := show(db.ForMigrations); statement != "0" || lock != "15s" {
		t.Fatalf("migrations: statement_timeout %s, lock_timeout %s", statement, lock)
	}
	if statement, _ := show(); statement != "10s" {
		t.Fatalf("requests: statement_timeout %s, want 10s", statement)
	}
}

// TestLedgerIsInsertOnly (BR-17): the database itself refuses to change,
// remove or empty the ledger.
func TestLedgerIsInsertOnly(t *testing.T) {
	pool := testsupport.DB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO billing.ledger (order_id, kind, amount_paise, reference, at) VALUES ($1, 'payment', 11800, 'pay_1', now())`, ids.New()); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE billing.ledger SET amount_paise = 1`,
		`DELETE FROM billing.ledger`,
		`TRUNCATE billing.ledger`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), "insert-only") {
			t.Fatalf("%s: %v, want it refused", q, err)
		}
	}
	var n int
	var amount int64
	if err := pool.QueryRow(ctx, `SELECT count(*), max(amount_paise) FROM billing.ledger`).Scan(&n, &amount); err != nil || n != 1 || amount != 11800 {
		t.Fatalf("ledger after the refused changes: %d rows, %d paise, %v", n, amount, err)
	}
}

// TestMigrationsDownAndUp: the newest migrations undo cleanly and apply
// again, on a database that already holds rows.
func TestMigrationsDownAndUp(t *testing.T) {
	pool := testsupport.DB(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO billing.ledger (order_id, kind, amount_paise, reference, at) VALUES ($1, 'payment', 100, 'p', now())`, ids.New()); err != nil {
		t.Fatal(err)
	}
	version := func() int64 {
		t.Helper()
		var v int64
		if err := pool.QueryRow(ctx, `SELECT max(version_id) FROM goose_db_version`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	latest := version()
	if latest < 20 {
		t.Fatalf("schema version %d, want 20 or later", latest)
	}
	// 00020: what the application's role may do in this database.
	const role = `SELECT (SELECT count(*) FROM information_schema.role_table_grants WHERE grantee = 'bricksmela_app'),
		(SELECT count(*) FROM pg_default_acl WHERE defaclacl::text LIKE '%bricksmela_app%'),
		has_table_privilege('bricksmela_app', 'billing.orders', 'INSERT'), has_table_privilege('bricksmela_app', 'billing.ledger', 'INSERT'),
		has_table_privilege('bricksmela_app', 'billing.ledger', 'UPDATE') OR has_table_privilege('bricksmela_app', 'admin.audit_log', 'DELETE')
			OR has_table_privilege('bricksmela_app', 'billing.orders', 'TRUNCATE') OR has_schema_privilege('bricksmela_app', 'billing', 'CREATE')`
	var grants, defaults int
	var rows, ledgerInsert, more bool
	if err := pool.QueryRow(ctx, role).Scan(&grants, &defaults, &rows, &ledgerInsert, &more); err != nil || grants == 0 || defaults != 3 ||
		!rows || !ledgerInsert || more {
		t.Fatalf("application role: %d table rights, %d default rights (want 3), rows %v, ledger insert %v, more than rows %v, %v",
			grants, defaults, rows, ledgerInsert, more, err)
	}
	const to = 15 // undoes 00016 and everything after it
	if err := db.MigrateTo(ctx, pool, to); err != nil {
		t.Fatalf("down to %d: %v", to, err)
	}
	if got := version(); got != to {
		t.Fatalf("after down: version %d", got)
	}
	var index, trigger bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('search.ls_duplicate_group') IS NOT NULL,
		EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'ledger_insert_only')`).Scan(&index, &trigger); err != nil || index || trigger {
		t.Fatalf("after down: index %v, trigger %v, %v", index, trigger, err)
	}
	// 00018 (request fingerprints) and 00019 (status checks) are undone too.
	const added = `SELECT (SELECT count(*) FROM information_schema.columns WHERE column_name = 'request_hash'
			AND table_schema || '.' || table_name IN ('billing.orders', 'engagement.leads', 'support.tickets')),
		(SELECT count(*) FROM pg_constraint WHERE contype = 'c' AND convalidated AND conname IN ('orders_state_check',
			'orders_audience_check', 'order_events_state_check', 'payments_status_check', 'ledger_kind_check', 'leads_status_check',
			'lead_events_status_check', 'listings_status_check', 'listings_previous_status_check', 'history_to_status_check',
			'history_from_status_check', 'tickets_status_check', 'decisions_decision_check', 'challenges_kind_check',
			'signatures_role_check'))`
	var columns, checks int
	if err := pool.QueryRow(ctx, added).Scan(&columns, &checks); err != nil || columns != 0 || checks != 0 {
		t.Fatalf("after down: %d request_hash columns, %d status checks, %v", columns, checks, err)
	}
	// 00020 undone: the role (it belongs to the server, and stays) has no
	// right left in this database.
	if err := pool.QueryRow(ctx, role).Scan(&grants, &defaults, &rows, &ledgerInsert, &more); err != nil || grants != 0 || defaults != 0 ||
		rows || ledgerInsert || more {
		t.Fatalf("after down, application role: %d table rights, %d default rights, rows %v, %v", grants, defaults, rows, err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if got := version(); got != latest {
		t.Fatalf("after up again: version %d, want %d", got, latest)
	}
	if err := pool.QueryRow(ctx, `SELECT to_regclass('search.ls_duplicate_group') IS NOT NULL,
		EXISTS (SELECT 1 FROM pg_trigger WHERE tgname = 'ledger_insert_only')`).Scan(&index, &trigger); err != nil || !index || !trigger {
		t.Fatalf("after up again: index %v, trigger %v, %v", index, trigger, err)
	}
	if err := pool.QueryRow(ctx, added).Scan(&columns, &checks); err != nil || columns != 3 || checks != 15 {
		t.Fatalf("after up again: %d request_hash columns (want 3), %d status checks (want 15), %v", columns, checks, err)
	}
	if err := pool.QueryRow(ctx, role).Scan(&grants, &defaults, &rows, &ledgerInsert, &more); err != nil || grants == 0 || defaults != 3 ||
		!rows || !ledgerInsert || more {
		t.Fatalf("after up again, application role: %d table rights, %d default rights, rows %v, more than rows %v, %v",
			grants, defaults, rows, more, err)
	}
}
