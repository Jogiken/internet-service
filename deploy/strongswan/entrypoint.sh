#!/bin/bash
# deploy/strongswan/entrypoint.sh
#
# 1. Reads RADIUS_SHARED_SECRET_FILE (Docker secret) and substitutes it into
#    a *rendered* copy of strongswan.conf (written to a tmpfs path under
#    /run, not /etc, so the container root filesystem can stay read_only —
#    see docker-compose.yml's `read_only: true` + `tmpfs: [/run]` for the
#    strongswan service). strongSwan honors the STRONGSWAN_CONF env var as
#    an override for the default /etc/strongswan.conf location.
# 2. Renders swanctl.conf from the template (__ACME_DOMAIN__ -> $ACME_DOMAIN)
#    directly into /etc/swanctl (the `swanctl-creds` named volume, always
#    writable regardless of the container's read_only root fs).
# 3. Runs a sidecar loop that watches /etc/swanctl/.reload-marker (written
#    atomically by deploy/certbot/deploy-hook.sh, docs/containerization-migration.md
#    §6) and runs `swanctl --load-creds --clear --noprompt` whenever it
#    changes, so certificate renewals take effect without restarting charon.
# 4. execs charon in the foreground (PID 1).
set -euo pipefail

: "${ACME_DOMAIN:?ACME_DOMAIN must be set}"
: "${VPN_PREFIX:?VPN_PREFIX must be set}"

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
case "$VPN_PREFIX" in
    *[!0-9./]* | */*/* | /* | */)
        echo "FATAL: VPN_PREFIX has an invalid format" >&2
        exit 1
        ;;
esac

RADIUS_SECRET_FILE="${RADIUS_SHARED_SECRET_FILE:-}"
if [ -z "$RADIUS_SECRET_FILE" ] || [ ! -f "$RADIUS_SECRET_FILE" ]; then
    echo "FATAL: RADIUS_SHARED_SECRET_FILE not set or file missing" >&2
    exit 1
fi
RADIUS_SECRET="$(cat "$RADIUS_SECRET_FILE")"
if [ "${#RADIUS_SECRET}" -lt 16 ] || [ "${#RADIUS_SECRET}" -gt 256 ]; then
    echo "FATAL: RADIUS shared secret must be 16-256 characters" >&2
    exit 1
fi
case "$RADIUS_SECRET" in
    *[!A-Za-z0-9._~+/=-]*)
        echo "FATAL: RADIUS shared secret contains unsafe characters" >&2
        exit 1
        ;;
esac

mkdir -p /run/vici
mkdir -p /etc/swanctl/x509 /etc/swanctl/x509ca /etc/swanctl/private /etc/swanctl/conf.d

# swanctl's own default socket path is /var/run/charon.vici, which does NOT
# match the vici plugin's configured socket (/run/vici/charon.vici, on the
# shared `vici-socket` volume — §3). Every swanctl invocation below must
# pass --uri explicitly, and --uri must come AFTER the subcommand
# (--load-all/--load-creds) — swanctl's option parser is per-subcommand;
# `swanctl --uri ... --load-all` yields "unrecognized option: uri" while
# `swanctl --load-all --uri ...` works. The socket ends up owned
# `ipsec:ipsec` mode 0660 once charon drops privileges. Both containers use
# the fixed ipsec GID 4242 as a supplementary group. Certbot's mode-0600 key
# is root-owned, so this root-run sidecar needs no DAC_OVERRIDE.
VICI_URI="unix:///run/vici/charon.vici"

# --- render strongswan.conf into a writable tmpfs path -----------------
RENDERED_CONF=/run/strongswan.conf.rendered
sed "s|%RADIUS_SHARED_SECRET%|${RADIUS_SECRET}|" /etc/strongswan.conf > "$RENDERED_CONF"
export STRONGSWAN_CONF="$RENDERED_CONF"

# --- render swanctl.conf (writable: /etc/swanctl is the swanctl-creds volume) --
sed -e "s|__ACME_DOMAIN__|${ACME_DOMAIN}|g" \
    -e "s|__VPN_PREFIX__|${VPN_PREFIX}|g" \
    /etc/swanctl/swanctl.conf.tpl > /etc/swanctl/swanctl.conf

# --- sidecar: reload creds whenever certbot's deploy-hook writes a new
#     .reload-marker -----------------------------------------------------
watch_reload_marker() {
    local marker=/etc/swanctl/.reload-marker
    local last=""
    while true; do
        if [ -f "$marker" ]; then
            cur="$(cat "$marker" 2>/dev/null || true)"
            if [ -n "$cur" ] && [ "$cur" != "$last" ]; then
                echo "entrypoint: .reload-marker changed (${cur}), reloading swanctl creds"
				if swanctl --load-creds --clear --noprompt --uri "$VICI_URI" \
				   && swanctl --load-conns --noprompt --uri "$VICI_URI"; then
                    last="$cur"
                else
                    echo "WARNING: swanctl --load-creds failed, will retry" >&2
                fi
            fi
        fi
        sleep 10
    done
}
watch_reload_marker &

# Best-effort initial load: on first boot there may be no certs yet (they
# arrive later via `make init-cert` / the certbot deploy-hook), so failure
# here is not fatal — the watch loop above will pick them up once written.
(
    # Wait for charon to create the vici socket rather than a fixed sleep.
    for _ in $(seq 1 30); do
        [ -S /run/vici/charon.vici ] && break
        sleep 1
    done
    swanctl --load-all --noprompt --uri "$VICI_URI" || echo "WARNING: initial swanctl --load-all failed (no certs yet?)" >&2
) &

# The source build installs the daemon below libexecdir's ipsec subdirectory.
# Charon starts as root for XFRM setup and then drops to the dedicated ipsec
# user/group configured at build time while retaining only the explicitly
# granted capabilities.
exec /usr/lib/strongswan/ipsec/charon
