#!/bin/sh
# deploy/docker/entrypoints/postgres-exporter-entrypoint.sh
#
# NOTE: uses the postgres superuser secret for simplicity. Before production,
# consider creating a dedicated read-only monitoring role (GRANT pg_monitor)
# in deploy/postgres/initdb/ instead of reusing the superuser credential.
set -eu

if [ ! -f /run/secrets/pg_root_password ]; then
    echo "FATAL: /run/secrets/pg_root_password not mounted" >&2
    exit 1
fi
pg_pass="$(cat /run/secrets/pg_root_password)"
export DATA_SOURCE_NAME="postgresql://postgres:${pg_pass}@postgres:5432/pba?sslmode=disable"

exec /bin/postgres_exporter --web.listen-address=0.0.0.0:9187
