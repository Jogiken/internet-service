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

RADIUS_SECRET_FILE="${RADIUS_SHARED_SECRET_FILE:-}"
if [ -z "$RADIUS_SECRET_FILE" ] || [ ! -f "$RADIUS_SECRET_FILE" ]; then
    echo "FATAL: RADIUS_SHARED_SECRET_FILE not set or file missing" >&2
    exit 1
fi
RADIUS_SECRET="$(cat "$RADIUS_SECRET_FILE")"

mkdir -p /run/vici
mkdir -p /etc/swanctl/x509 /etc/swanctl/x509ca /etc/swanctl/private /etc/swanctl/conf.d

# swanctl's own default socket path is /var/run/charon.vici, which does NOT
# match the vici plugin's configured socket (/run/vici/charon.vici, on the
# shared `vici-socket` volume — §3). Every swanctl invocation below must
# pass --uri explicitly, and --uri must come AFTER the subcommand
# (--load-all/--load-creds) — swanctl's option parser is per-subcommand;
# `swanctl --uri ... --load-all` yields "unrecognized option: uri" while
# `swanctl --load-all --uri ...` works. Also: the socket ends up owned
# `ipsec:ipsec` mode 0660 once charon drops privileges (§ below), and the
# private key deploy/certbot/deploy-hook.sh writes into this same
# swanctl-creds volume is mode 0600 owned by whatever UID the certbot
# container runs as (root) — two different UID spaces across containers, so
# rather than trying to align them, this script (which stays root) is
# granted CAP_DAC_OVERRIDE in docker-compose.yml specifically so these
# swanctl invocations can read/connect regardless of ownership.
VICI_URI="unix:///run/vici/charon.vici"

# --- render strongswan.conf into a writable tmpfs path -----------------
RENDERED_CONF=/run/strongswan.conf.rendered
sed "s|%RADIUS_SHARED_SECRET%|${RADIUS_SECRET}|" /etc/strongswan.conf > "$RENDERED_CONF"
export STRONGSWAN_CONF="$RENDERED_CONF"

# --- render swanctl.conf (writable: /etc/swanctl is the swanctl-creds volume) --
sed "s|__ACME_DOMAIN__|${ACME_DOMAIN}|g" /etc/swanctl/swanctl.conf.tpl > /etc/swanctl/swanctl.conf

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
                if swanctl --load-creds --clear --noprompt --uri "$VICI_URI"; then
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

# The alpine strongswan package installs the charon daemon binary under
# /usr/lib/strongswan/ (not on $PATH — only charon-cmd, the CLI test tool,
# is installed to /usr/sbin). Confirmed by inspecting the built image.
exec /usr/lib/strongswan/charon
