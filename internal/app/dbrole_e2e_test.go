package app_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"bricksmela/backend/internal/app"
	"bricksmela/backend/internal/apptest"
	"bricksmela/backend/internal/billing"
	"bricksmela/backend/internal/platform/db"
	"bricksmela/backend/internal/testsupport"
)

// The API and the worker connect as a role that owns nothing (migration
// 00020). Here the whole application runs as that role: a listing is
// published, a plan is bought and paid, a second payment is refunded, jobs
// and the retention clean-up run. Then every way to change the schema or
// the safeguards is tried with the same connection and refused by
// PostgreSQL itself.
func TestApplicationRoleOwnsNothing(t *testing.T) {
	t.Setenv(testsupport.RoleEnv, db.AppRole)
	e := apptest.New(t)
	ctx := context.Background()
	pool := e.App.D.Pool

	// The owner's connection to the same database: what a migration uses.
	ownerCfg := pool.Config().ConnConfig.Copy()
	delete(ownerCfg.RuntimeParams, "role")
	owner, err := pgx.ConnectConfig(ctx, ownerCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close(ctx)

	var user string
	var super, createDB, createRole, replication, bypassRLS bool
	if err := pool.QueryRow(ctx, `SELECT current_user, rolsuper, rolcreatedb, rolcreaterole, rolreplication, rolbypassrls
		FROM pg_roles WHERE rolname = current_user`).Scan(&user, &super, &createDB, &createRole, &replication, &bypassRLS); err != nil {
		t.Fatal(err)
	}
	if user != db.AppRole || super || createDB || createRole || replication || bypassRLS {
		t.Fatalf("the application works as %s (superuser %v, createdb %v, createrole %v, replication %v, bypassrls %v)",
			user, super, createDB, createRole, replication, bypassRLS)
	}
	// It owns no table, index, sequence, function, type, schema or database,
	// and is a member of no other role.
	var owned int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM pg_class WHERE relowner = r.oid) + (SELECT count(*) FROM pg_proc WHERE proowner = r.oid) +
		(SELECT count(*) FROM pg_type WHERE typowner = r.oid) + (SELECT count(*) FROM pg_namespace WHERE nspowner = r.oid) +
		(SELECT count(*) FROM pg_database WHERE datdba = r.oid) + (SELECT count(*) FROM pg_auth_members WHERE member = r.oid)
		FROM pg_roles r WHERE r.rolname = current_user`).Scan(&owned); err != nil {
		t.Fatal(err)
	}
	if owned != 0 {
		t.Fatalf("the application's role owns or belongs to %d things", owned)
	}

	// The process knows it and says so on /metrics; the owner's connection
	// is the one that is flagged.
	if role, privileged, err := db.Privileged(ctx, pool); err != nil || role != db.AppRole || privileged {
		t.Fatalf("the application's role is reported as %s, privileged %v, %v", role, privileged, err)
	}
	var metrics bytes.Buffer
	e.App.Metrics.Write(&metrics)
	if !strings.Contains(metrics.String(), "\nbm_db_role_privileged 0\n") {
		t.Fatal("/metrics does not show bm_db_role_privileged 0")
	}

	// The application, end to end, as that role.
	seedPlace(t, e)
	ownerUser := signUp(t, e, "owner", "owner@example.com", "Asha Roy")
	listing := publishListing(t, e, ownerUser, "Asha Roy")
	tenant := signUp(t, e, "tenant", "tara@example.com", "Tara Sen")
	buy(t, e, tenant, "tenant30")
	tenant.Do(http.MethodGet, "/listings/"+listing, nil, "").Must(t, http.StatusOK)
	var orderID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM billing.orders WHERE state = 'success'`).Scan(&orderID); err != nil {
		t.Fatal(err)
	}
	// A second payment of the same order: recorded, and refunded by the job
	// (ledger lines written by the role that may not change them later).
	second := e.Cashfree.Pay(orderID)
	if code := cashfreeWebhook(t, e, map[string]any{"type": "PAYMENT_SUCCESS_WEBHOOK", "data": map[string]any{
		"order":   map[string]any{"order_id": orderID},
		"payment": map[string]any{"cf_payment_id": second, "payment_status": "SUCCESS", "payment_amount": 118, "payment_currency": "INR"}}},
		e.Clock.Now(), false); code != http.StatusNoContent {
		t.Fatalf("webhook as the application's role: %d", code)
	}
	e.RunJobs("")
	// Staff: an account, a sign-in with a second factor, a password change
	// and the audit log lines those write.
	staff(t, e, "owner@bricksmela.com", "Owner Account", true, nil)
	e.Advance(3 * time.Minute)
	e.Periodic(billing.ReconcileArgs{})
	e.Advance(40 * 24 * time.Hour)
	e.Periodic(app.PurgeArgs{})
	e.Periodic(app.HousekeepingArgs{})
	var ledger, audit int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM billing.ledger), (SELECT count(*) FROM admin.audit_log)`).Scan(&ledger, &audit); err != nil {
		t.Fatal(err)
	}
	if ledger < 2 || audit == 0 {
		t.Fatalf("ledger lines %d, audit lines %d: the flow did not write what it should", ledger, audit)
	}
	// The job queue's nightly index rebuild, as that role.
	if _, err := pool.Exec(ctx, `REINDEX INDEX CONCURRENTLY river_job_kind`); err != nil {
		t.Fatalf("the job queue's index rebuild: %v", err)
	}

	// Everything else is refused with PostgreSQL's "insufficient privilege".
	for what, sql := range map[string]string{
		"create a table":                  `CREATE TABLE public.probe (n int)`,
		"create a table in a schema":      `CREATE TABLE billing.probe (n int)`,
		"create a schema":                 `CREATE SCHEMA probe`,
		"drop a table":                    `DROP TABLE billing.orders CASCADE`,
		"add a column":                    `ALTER TABLE billing.orders ADD COLUMN probe int`,
		"drop a constraint":               `ALTER TABLE billing.orders DROP CONSTRAINT orders_state_check`,
		"create an index":                 `CREATE INDEX probe ON billing.orders (created_at)`,
		"drop an index":                   `DROP INDEX billing.orders_pkey`,
		"empty a table":                   `TRUNCATE billing.orders CASCADE`,
		"empty the ledger":                `TRUNCATE billing.ledger`,
		"change a ledger line":            `UPDATE billing.ledger SET amount_paise = 0`,
		"delete a ledger line":            `DELETE FROM billing.ledger`,
		"change a signed declaration":     `UPDATE declaration.signatures SET role = 'owner'`,
		"delete the audit log":            `DELETE FROM admin.audit_log`,
		"change the audit log":            `UPDATE admin.audit_log SET action = 'x'`,
		"switch the ledger trigger off":   `ALTER TABLE billing.ledger DISABLE TRIGGER ledger_insert_only`,
		"drop the ledger trigger":         `DROP TRIGGER ledger_insert_only ON billing.ledger`,
		"replace the trigger's function":  `CREATE OR REPLACE FUNCTION declaration.refuse_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$`,
		"create a function":               `CREATE FUNCTION billing.probe() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		"switch all triggers off":         `SET session_replication_role = replica`,
		"rewrite the migration history":   `DELETE FROM public.goose_db_version`,
		"add to the migration history":    `INSERT INTO public.goose_db_version (version_id, is_applied) VALUES (999, true)`,
		"create a role":                   `CREATE ROLE probe_role`,
		"make itself a superuser":         `ALTER ROLE ` + db.AppRole + ` SUPERUSER`,
		"give itself the tables":          `ALTER TABLE billing.orders OWNER TO ` + db.AppRole,
		"create a database":               `CREATE DATABASE probe_db`,
		"install an extension":            `CREATE EXTENSION IF NOT EXISTS pg_stat_statements`,
		"change the server's settings":    `ALTER SYSTEM SET log_statement = 'none'`,
		"read a file on the server":       `SELECT pg_read_file('postgresql.conf')`,
		"run a program on the server":     `COPY billing.orders TO PROGRAM 'true'`,
		"rebuild another table's indexes": `REINDEX TABLE billing.orders`,
	} {
		// SET ROLE inside the session is refused too: the role is a member
		// of nothing, so it has no other role to become.
		_, err := pool.Exec(ctx, sql)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "42501" {
			t.Errorf("%s: %v, want it refused (42501)", what, err)
		}
	}
	// It cannot pass its rights on: PostgreSQL answers a GRANT from a role
	// without the grant option with a warning and grants nothing.
	if _, err := pool.Exec(ctx, `GRANT ALL ON billing.orders TO PUBLIC`); err != nil {
		t.Fatalf("grant: %v", err)
	}
	var public int
	if err := owner.QueryRow(ctx, `SELECT count(*) FROM information_schema.role_table_grants
		WHERE grantee = 'PUBLIC' AND table_schema NOT IN ('pg_catalog', 'information_schema', 'public', 'tiger', 'topology')`).Scan(&public); err != nil {
		t.Fatal(err)
	}
	if public != 0 {
		t.Fatalf("%d table rights are open to every role", public)
	}
	// Nothing above changed anything.
	var probes, ledgerAfter int
	if err := owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_class WHERE relname = 'probe') +
		(SELECT count(*) FROM pg_roles WHERE rolname = 'probe_role') + (SELECT count(*) FROM pg_database WHERE datname = 'probe_db'),
		(SELECT count(*) FROM billing.ledger)`).Scan(&probes, &ledgerAfter); err != nil {
		t.Fatal(err)
	}
	if probes != 0 || ledgerAfter != ledger {
		t.Fatalf("a refused statement left %d objects behind; ledger lines %d, were %d", probes, ledgerAfter, ledger)
	}

	// A table a later migration adds is usable at once, without a grant in
	// that migration, and still not the application's to change.
	if _, err := owner.Exec(ctx, `CREATE TABLE billing.later_probe (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, n int)`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO billing.later_probe (n) VALUES (1)`); err != nil {
		t.Fatalf("a table added by a later migration: %v", err)
	}
	var pg *pgconn.PgError
	if _, err := pool.Exec(ctx, `DROP TABLE billing.later_probe`); !errors.As(err, &pg) || pg.Code != "42501" {
		t.Fatalf("dropping a table added later: %v", err)
	}
}
