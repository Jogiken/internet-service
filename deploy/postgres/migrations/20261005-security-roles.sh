#!/bin/sh
set -eu

: "${GRAFANA_DB_PASSWORD:?GRAFANA_DB_PASSWORD must be set}"
: "${MONITORING_DB_PASSWORD:?MONITORING_DB_PASSWORD must be set}"
: "${PBA_DB_PASSWORD:?PBA_DB_PASSWORD must be set}"
: "${RADIUS_DB_PASSWORD:?RADIUS_DB_PASSWORD must be set}"
: "${WEB_DB_PASSWORD:?WEB_DB_PASSWORD must be set}"

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres <<-'EOSQL'
	\getenv grafana_password GRAFANA_DB_PASSWORD
	\getenv monitoring_password MONITORING_DB_PASSWORD
	\getenv pba_password PBA_DB_PASSWORD
	\getenv radius_password RADIUS_DB_PASSWORD
	\getenv web_password WEB_DB_PASSWORD
	SELECT 'CREATE ROLE grafana LOGIN'
	WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'grafana') \gexec
	SELECT 'CREATE ROLE monitoring LOGIN'
	WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'monitoring') \gexec
	ALTER ROLE grafana WITH LOGIN PASSWORD :'grafana_password';
	ALTER ROLE monitoring WITH LOGIN PASSWORD :'monitoring_password';
	ALTER ROLE pba WITH LOGIN PASSWORD :'pba_password';
	ALTER ROLE freeradius WITH LOGIN PASSWORD :'radius_password';
	ALTER ROLE web WITH LOGIN PASSWORD :'web_password';
	GRANT pg_monitor TO monitoring;
	GRANT CONNECT ON DATABASE pba TO grafana, monitoring;
EOSQL

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname pba <<-'EOSQL'
	GRANT USAGE ON SCHEMA public TO grafana;
	GRANT SELECT ON TABLE pba_sessions TO grafana;
EOSQL

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname radius <<-'EOSQL'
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
	REVOKE ALL ON TABLE radcheck FROM web;
	REVOKE ALL ON SEQUENCE radcheck_id_seq FROM web;
	REVOKE ALL ON FUNCTION public.set_radius_password(VARCHAR, VARCHAR) FROM PUBLIC;
	GRANT EXECUTE ON FUNCTION public.set_radius_password(VARCHAR, VARCHAR) TO web;
EOSQL
