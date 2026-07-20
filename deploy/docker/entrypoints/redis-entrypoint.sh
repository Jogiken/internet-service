#!/bin/sh
# deploy/docker/entrypoints/redis-entrypoint.sh
#
# Reads the shared Redis AUTH password from the Docker secret file (single
# source of truth for both pba-controller's and web's requirepass value —
# redis-server has one global password, see docker-compose.yml comments)
# and hands it to redis-server on the command line via env expansion, since
# redis-server itself has no *_FILE convention.
set -eu

if [ ! -f /run/secrets/redis_password ]; then
    echo "FATAL: /run/secrets/redis_password not mounted" >&2
    exit 1
fi
REDIS_PASS="$(cat /run/secrets/redis_password)"

exec redis-server --requirepass "$REDIS_PASS" --appendonly yes
