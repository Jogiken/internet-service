#!/bin/sh
# deploy/docker/entrypoints/nginx-entrypoint.sh
#
# Implements the "expected startup contract" documented in
# deploy/nginx/README.md and docs/containerization-migration.md §6:
#   - if /etc/letsencrypt/live/${ACME_DOMAIN}/fullchain.pem does not exist
#     yet, render conf.d/http-only.conf.template (plain HTTP, ACME
#     challenge + portal) to /etc/nginx/conf.d/default.conf;
#   - once it exists, render conf.d/tls.conf.template instead (443 TLS
#     termination + 80->443 redirect) and reload;
#   - re-check and reload every 6h so certificate renewals
#     (deploy/certbot/deploy-hook.sh does NOT touch nginx directly; nginx
#     picks up new cert files on this timer) take effect without a
#     container restart.
#
# Template source: /etc/nginx/templates (bind-mounted from deploy/nginx/conf.d/,
# read-only). Rendered output target: /etc/nginx/conf.d/default.conf, which
# must be a writable path inside the container (tmpfs — see
# docker-compose.yml's `tmpfs: [/etc/nginx/conf.d]` for the nginx service).
set -eu

: "${ACME_DOMAIN:?ACME_DOMAIN must be set}"
if [ "${#ACME_DOMAIN}" -gt 253 ]; then
    echo "FATAL: ACME_DOMAIN is too long" >&2
    exit 1
fi
case "$ACME_DOMAIN" in
    *[!A-Za-z0-9.-]* | .* | *.)
        echo "FATAL: ACME_DOMAIN has an invalid format" >&2
        exit 1
        ;;
esac

TEMPLATES=/etc/nginx/templates
TARGET=/etc/nginx/conf.d/default.conf
LIVE_CERT="/etc/letsencrypt/live/${ACME_DOMAIN}/fullchain.pem"

render() {
    mkdir -p /etc/nginx/conf.d
    if [ -f "$LIVE_CERT" ]; then
        tmpl="$TEMPLATES/tls.conf.template"
        mode="tls"
    else
        tmpl="$TEMPLATES/http-only.conf.template"
        mode="http-only"
    fi
    envsubst '${ACME_DOMAIN}' < "$tmpl" > "${TARGET}.new"
    mv "${TARGET}.new" "$TARGET"
    echo "nginx-entrypoint: rendered ${mode} config for ${ACME_DOMAIN}"
}

render
nginx -g 'daemon off;' &
nginx_pid=$!

term() {
    kill -TERM "$nginx_pid" 2>/dev/null || true
}
trap term TERM INT

while kill -0 "$nginx_pid" 2>/dev/null; do
    # Sleep in the background so TERM/INT interrupt promptly instead of
    # waiting out the full 6h.
    sleep 21600 &
    wait "$!" || true
    kill -0 "$nginx_pid" 2>/dev/null || break
    render
    nginx -s reload || echo "WARNING: nginx -s reload failed" >&2
done

wait "$nginx_pid"
