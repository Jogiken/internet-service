#!/bin/sh
# deploy/docker/entrypoints/redis-exporter-entrypoint.sh
#
# oliver006/redis_exporter has no *_FILE convention; read its dedicated ACL
# password from the Docker secret file and export it as a plain env var
# before exec'ing the exporter binary.
set -eu

if [ ! -f /run/secrets/redis_exporter_password ]; then
	echo "FATAL: /run/secrets/redis_exporter_password not mounted" >&2
	exit 1
fi
export REDIS_USER=exporter
REDIS_PASSWORD="$(cat /run/secrets/redis_exporter_password)"
export REDIS_PASSWORD

exec /redis_exporter --redis.addr=redis://redis:6379 --web.listen-address=0.0.0.0:9121
