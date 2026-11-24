-- media-api PostgreSQL privileges: migration (owner) role and runtime role.
--
-- Idempotent. Run with psql as a role that may grant on the schema's tables
-- (a superuser, or on Amazon RDS the master user granted membership in the
-- migration role), AFTER every `media-api migrate up`:
--
--   psql "$ADMIN_URL" -v ON_ERROR_STOP=1 \
--        -v db=media_api -v schema=public \
--        -v migrator=media_api_migrator -v runtime=media_api_app \
--        -f deployments/postgres/roles.sql
--
-- Both roles must already exist (CREATE ROLE ... LOGIN, passwords managed
-- outside this repository). Before the very first `migrate up`, the
-- migration role must own the schema (the first statement below, or
-- CREATE DATABASE ... OWNER the migration role).
--
-- Model:
--   migrator  owns the schema and every table; runs `migrate up/status` and
--             `migrate seed-dev`. Never used by the API.
--   runtime   used by the API (DATABASE_URL of the Deployment). Reads every
--             table, inserts media and updates only the lifecycle columns
--             the application writes. No DELETE, TRUNCATE, REFERENCES,
--             TRIGGER, DDL or TEMP; cannot change owner_id, title or a
--             declared upload; cannot write users, grants or
--             schema_migrations.
--
-- The runtime role also needs EXECUTE on pg_advisory_xact_lock(integer,
-- integer) and hashtext(text) (pending-upload cap). PostgreSQL grants both
-- to PUBLIC by default; do not revoke them.
--
-- Works on PostgreSQL 14 and later. When a migration adds a table or a
-- column the API writes, update this file and TestRuntimeRoleLeastPrivilege.

\set ON_ERROR_STOP on

-- Schema: owned by the migration role; nobody else may create objects in
-- it (PostgreSQL 14 grants CREATE on public to PUBLIC by default).
ALTER SCHEMA :"schema" OWNER TO :"migrator";
REVOKE CREATE ON SCHEMA :"schema" FROM PUBLIC;
REVOKE ALL ON SCHEMA :"schema" FROM :"runtime";
GRANT USAGE ON SCHEMA :"schema" TO :"runtime";

-- Database: connect only; no temporary tables for PUBLIC.
REVOKE TEMPORARY ON DATABASE :"db" FROM PUBLIC;
GRANT CONNECT ON DATABASE :"db" TO :"migrator", :"runtime";

-- Tables: start from nothing (this also revokes column privileges), then
-- grant exactly what the API uses.
REVOKE ALL ON ALL TABLES IN SCHEMA :"schema" FROM PUBLIC;
REVOKE ALL ON ALL TABLES IN SCHEMA :"schema" FROM :"runtime";

GRANT SELECT ON :"schema".users, :"schema".media, :"schema".access_grants, :"schema".schema_migrations TO :"runtime";

-- Creating an upload (repository CreateMedia / CreatePendingUpload).
GRANT INSERT (id, owner_id, title, description, duration_seconds, status, manifest_path,
              created_at, updated_at, upload_content_type, upload_size_bytes, upload_url_expires_at)
    ON :"schema".media TO :"runtime";

-- Lifecycle transitions, URL renewal and stale-upload cleanup. This UPDATE
-- privilege also allows the row locks (SELECT ... FOR UPDATE [SKIP LOCKED])
-- those operations take.
GRANT UPDATE (status, manifest_path, source_object_key, published_at, failure_reason, updated_at,
              source_version_id, source_etag, source_size_bytes, source_content_type,
              upload_url_expires_at)
    ON :"schema".media TO :"runtime";
