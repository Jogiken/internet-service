#!/bin/sh
# deploy/docker/entrypoints/postgres-exporter-entrypoint.sh
#
set -eu

if [ ! -f /run/secrets/postgres_exporter_dsn ]; then
	echo "FATAL: /run/secrets/postgres_exporter_dsn not mounted" >&2
	exit 1
fi
DATA_SOURCE_NAME="$(cat /run/secrets/postgres_exporter_dsn)"
export DATA_SOURCE_NAME

exec /bin/postgres_exporter --web.listen-address=0.0.0.0:9187
