-- +goose Up
-- The API and the worker connect as bricksmela_app: a role that owns
-- nothing. It can read and write rows and nothing else: it cannot create,
-- alter or drop a table, an index, a function or a trigger, cannot empty a
-- table, and cannot change the insert-only records or the migration
-- history. Migrations keep running as the owner of the schema (the role
-- that runs this file). So a bug or an injected statement in a request
-- can change data the request could change anyway, but not the schema and
-- not the safeguards.
--
-- The role is made without a login. To use it, the operator gives it one:
--   ALTER ROLE bricksmela_app LOGIN;   then   \password bricksmela_app
-- (deploy/OPERATIONS.md). Roles belong to the server, not to one database,
-- so it may exist already.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'bricksmela_app') THEN
        CREATE ROLE bricksmela_app NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
    END IF;
EXCEPTION WHEN duplicate_object OR unique_violation THEN
    NULL; -- made at the same moment from another database of this server
END $$;
-- +goose StatementEnd

-- Rows of every table that exists now, in every schema of the application
-- (PostGIS's own geocoder schemas are left out).
-- +goose StatementBegin
DO $$
DECLARE s text;
BEGIN
    FOR s IN SELECT nspname FROM pg_namespace
        WHERE nspname NOT LIKE 'pg\_%' AND nspname NOT IN ('information_schema', 'tiger', 'tiger_data', 'topology')
    LOOP
        EXECUTE format('GRANT USAGE ON SCHEMA %I TO bricksmela_app', s);
        EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %I TO bricksmela_app', s);
        EXECUTE format('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %I TO bricksmela_app', s);
    END LOOP;
END $$;
-- +goose StatementEnd

-- And of everything the owner creates later (a new migration's tables, the
-- job queue's tables), without each migration having to remember.
ALTER DEFAULT PRIVILEGES GRANT USAGE ON SCHEMAS TO bricksmela_app;
ALTER DEFAULT PRIVILEGES GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO bricksmela_app;
ALTER DEFAULT PRIVILEGES GRANT USAGE, SELECT ON SEQUENCES TO bricksmela_app;

-- Insert-only records (BR-17, the signed declarations, the staff audit log):
-- triggers already refuse a change; the role is not even allowed to try.
REVOKE UPDATE, DELETE ON billing.ledger, declaration.signatures, admin.audit_log FROM bricksmela_app;
-- The migration history is read by the health of a deploy, never written by
-- the application.
REVOKE INSERT, UPDATE, DELETE ON public.goose_db_version FROM bricksmela_app;

-- +goose Down
-- The role itself stays: it belongs to the server and other databases may
-- use it. Everything it was given in this database is taken back.
ALTER DEFAULT PRIVILEGES REVOKE USAGE, SELECT ON SEQUENCES FROM bricksmela_app;
ALTER DEFAULT PRIVILEGES REVOKE SELECT, INSERT, UPDATE, DELETE ON TABLES FROM bricksmela_app;
ALTER DEFAULT PRIVILEGES REVOKE USAGE ON SCHEMAS FROM bricksmela_app;
-- +goose StatementBegin
DO $$
DECLARE s text;
BEGIN
    FOR s IN SELECT nspname FROM pg_namespace
        WHERE nspname NOT LIKE 'pg\_%' AND nspname NOT IN ('information_schema', 'tiger', 'tiger_data', 'topology')
    LOOP
        EXECUTE format('REVOKE ALL ON ALL SEQUENCES IN SCHEMA %I FROM bricksmela_app', s);
        EXECUTE format('REVOKE ALL ON ALL TABLES IN SCHEMA %I FROM bricksmela_app', s);
        EXECUTE format('REVOKE ALL ON SCHEMA %I FROM bricksmela_app', s);
    END LOOP;
END $$;
-- +goose StatementEnd
