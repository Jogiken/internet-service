#!/bin/sh
# deploy/postgres/initdb/02-radius.sh
#
# Mounted at /docker-entrypoint-initdb.d/02-radius.sh. Like 01-pba.sh, this
# only runs once against a completely empty PGDATA volume (official
# `postgres` image behavior) and is not the restore path — see 01-pba.sh's
# header and docs/containerization-migration.md §7 for the explicit
# pg_dump/pg_restore procedure used during migration/rollback.
#
# Creates:
#   - role `freeradius` (LOGIN, password from $RADIUS_DB_PASSWORD): SELECT
#     only on radcheck. Used by the freeradius container's rlm_sql module
#     (see deploy/freeradius/mods-available/sql).
#   - role `web`        (LOGIN, password from $WEB_DB_PASSWORD): EXECUTE only
#     on a SECURITY DEFINER upsert function; it cannot read NT hashes. Used by
#     web/index.php's
#     WEB_PG_CONNSTR (that connection string's embedded username/password
#     must be `web` / $WEB_DB_PASSWORD for the two to match).
#   - database `radius`
#   - table `radcheck` (id, username, attribute, op, value), with
#     UNIQUE(username, attribute) so web/index.php's
#     `INSERT ... ON CONFLICT (username, attribute) DO UPDATE` upsert works.
#
# NOTE ON CONTRACT: the originally agreed password env vars were
# POSTGRES_PASSWORD / PBA_DB_PASSWORD / RADIUS_DB_PASSWORD. Giving `web` its
# own PostgreSQL role (least privilege: no DELETE/UPDATE for freeradius,
# no radcheck access for anything else) requires a distinct password, so
# WEB_DB_PASSWORD is added here — see the web/index.php + this script's
# report notes. WEB_PG_CONNSTR itself (already-agreed contract var) is
# expected to embed `web` / $WEB_DB_PASSWORD as its credentials, e.g.
# postgres://web:<WEB_DB_PASSWORD>@postgres:5432/radius?sslmode=disable
#
# No password value is written into this script; see 01-pba.sh's header for
# the `\getenv` / *_FILE rationale.

set -eu

: "${RADIUS_DB_PASSWORD:?RADIUS_DB_PASSWORD must be set}"
: "${WEB_DB_PASSWORD:?WEB_DB_PASSWORD must be set}"

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres <<-'EOSQL'
	\getenv radius_password RADIUS_DB_PASSWORD
	\getenv web_password WEB_DB_PASSWORD

	CREATE ROLE freeradius LOGIN PASSWORD :'radius_password';
	CREATE ROLE web        LOGIN PASSWORD :'web_password';

	CREATE DATABASE radius;

	GRANT CONNECT ON DATABASE radius TO freeradius, web;
EOSQL

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname radius <<-'EOSQL'
	CREATE TABLE IF NOT EXISTS radcheck (
	    id        BIGSERIAL PRIMARY KEY,
	    username  VARCHAR(64)  NOT NULL,
	    attribute VARCHAR(64)  NOT NULL DEFAULT '',
	    op        VARCHAR(2)   NOT NULL DEFAULT '==',
	    value     VARCHAR(253) NOT NULL DEFAULT '',
	    UNIQUE (username, attribute)
	);

	CREATE INDEX IF NOT EXISTS radcheck_username ON radcheck (username);

	CREATE OR REPLACE FUNCTION public.set_radius_password(p_username VARCHAR, p_value VARCHAR)
	RETURNS void
	LANGUAGE sql
	SECURITY DEFINER
	SET search_path = pg_catalog, public
	AS $function$
		INSERT INTO public.radcheck (username, attribute, op, value)
		VALUES (p_username, 'NT-Password', ':=', p_value)
		ON CONFLICT (username, attribute)
		DO UPDATE SET op = EXCLUDED.op, value = EXCLUDED.value;
	$function$;

	GRANT USAGE ON SCHEMA public TO freeradius, web;

	GRANT SELECT ON radcheck TO freeradius;
	REVOKE ALL ON radcheck FROM web;
	REVOKE ALL ON SEQUENCE radcheck_id_seq FROM web;
	REVOKE ALL ON FUNCTION public.set_radius_password(VARCHAR, VARCHAR) FROM PUBLIC;
	GRANT EXECUTE ON FUNCTION public.set_radius_password(VARCHAR, VARCHAR) TO web;
EOSQL
