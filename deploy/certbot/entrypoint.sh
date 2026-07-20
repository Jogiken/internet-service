#!/bin/sh
# deploy/certbot/entrypoint.sh
#
# Steady-state renewal loop: `certbot renew` only acts on certificates that
# are within their renewal window, so running it every 12h is safe and is
# the mechanism docs/containerization-migration.md §6 specifies. Initial
# issuance is NOT done here — see deploy/docker/Makefile's `init-cert`
# target, which runs `certbot certonly` once, interactively, against
# --staging first.
set -eu

echo "certbot: renew loop starting (every 12h)"
while true; do
    if [ -d /etc/letsencrypt/live ] && [ -n "$(ls -A /etc/letsencrypt/live 2>/dev/null)" ]; then
        certbot renew --deploy-hook /deploy-hook.sh --webroot -w /var/www/certbot \
            || echo "WARNING: certbot renew failed, will retry next cycle" >&2
    else
        echo "certbot: no certificates issued yet, skipping renew cycle (run 'make init-cert' first)"
    fi
    sleep 43200
done
