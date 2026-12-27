#!/bin/sh
# deploy/postgres/initdb/01-pba.sh
#
# Mounted at /docker-entrypoint-initdb.d/01-pba.sh in the official `postgres`
# image. Per that image's entrypoint, everything under
# /docker-entrypoint-initdb.d/ runs ONCE, only when PGDATA is completely
# empty (first container start on a fresh volume). It does NOT run again on
# subsequent starts, and it must NOT be relied on for restoring an existing
# `pba_sessions` dump onto an already-initialized volume — that is a
# separate, explicit `pg_dump` / `pg_restore` procedure
# (docs/containerization-migration.md §7), performed manually during
# migration/rollback, which bypasses this script entirely.
#
# Creates:
#   - role `pba`      (LOGIN, password from $PBA_DB_PASSWORD)
#   - database `pba`, owned by `pba`
#   - the `pba_sessions` table + indexes from schema/pba_sessions.sql,
#     applied by running psql against the sql file rather than duplicating
#     its contents here (compose is expected to mount schema/pba_sessions.sql
#     at /docker-entrypoint-initdb.d/sql/pba_sessions.sql; that path lives
#     under a subdirectory so the entrypoint's own auto-run globbing does
#     NOT pick it up separately — it is only applied via the explicit `psql
#     -f` call below).
#
# No password value is written into this script. `\getenv` (psql, PG10+)
# reads PBA_DB_PASSWORD directly from the process environment at run time;
# resolving `PBA_DB_PASSWORD_FILE` (Docker secret) into `PBA_DB_PASSWORD`
# before this script runs is the compose/image entrypoint's responsibility,
# the same way the official image itself resolves `POSTGRES_PASSWORD_FILE`.

set -eu

: "${PBA_DB_PASSWORD:?PBA_DB_PASSWORD must be set}"
: "${GRAFANA_DB_PASSWORD:?GRAFANA_DB_PASSWORD must be set}"
: "${MONITORING_DB_PASSWORD:?MONITORING_DB_PASSWORD must be set}"

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres <<-'EOSQL'
	\getenv pba_password PBA_DB_PASSWORD
	\getenv grafana_password GRAFANA_DB_PASSWORD
	\getenv monitoring_password MONITORING_DB_PASSWORD
	CREATE ROLE pba LOGIN PASSWORD :'pba_password';
	CREATE ROLE grafana LOGIN PASSWORD :'grafana_password';
	CREATE ROLE monitoring LOGIN PASSWORD :'monitoring_password';
	GRANT pg_monitor TO monitoring;
	CREATE DATABASE pba OWNER pba;
	GRANT CONNECT ON DATABASE pba TO grafana, monitoring;
EOSQL

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname pba \
	-f /docker-entrypoint-initdb.d/sql/pba_sessions.sql

# schema/pba_sessions.sql doesn't set ownership (it's written to be run "as
# the pba PostgreSQL user or any superuser" per its own header); make sure
# the pba role actually owns what it just created, matching PBA_PG_DSN /
# WEB_PG_CONNSTR-style connections that authenticate as `pba`.
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname pba <<-'EOSQL'
	ALTER TABLE pba_sessions OWNER TO pba;
	GRANT USAGE, SELECT ON SEQUENCE pba_sessions_id_seq TO pba;
	GRANT USAGE ON SCHEMA public TO grafana;
	GRANT SELECT ON pba_sessions TO grafana;
EOSQL
