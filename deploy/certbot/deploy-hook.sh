#!/bin/sh
# deploy/certbot/deploy-hook.sh
#
# Invoked by certbot after a successful issue/renew ($RENEWED_LINEAGE set).
# docs/containerization-migration.md §6: strongSwan only reads the first
# certificate in a multi-cert PEM, and Let's Encrypt's chain.pem length is
# not fixed (RSA vs ECDSA, cross-signing), so this splits the chain into an
# arbitrary number of individual PEMs, verifies everything, then atomically
# swaps the result into the swanctl-creds volume and drops a serial-tagged
# .reload-marker for the strongswan sidecar (deploy/strongswan/entrypoint.sh)
# to pick up.
#
# On any verification failure, `set -eu` aborts before step 3, leaving the
# previous (still-valid) generation in $SWAN untouched.
set -eu

L="${RENEWED_LINEAGE:-}"        # /etc/letsencrypt/live/<domain>
SWAN=/swanctl                    # swanctl-creds volume, shared with strongswan

if [ -z "$L" ] || [ ! -d "$L" ]; then
    echo "FATAL: RENEWED_LINEAGE ($L) not set or missing" >&2
    exit 1
fi

mkdir -p "$SWAN/x509" "$SWAN/x509ca" "$SWAN/private"
TMP=$(mktemp -d "$SWAN/.staging-XXXXXX")
cleanup() { rm -rf "$TMP"; }
trap cleanup EXIT

# 1) Stage: leaf cert / private key (copied — swanctl does not accept
#    symlinks for private keys) / chain split into N individual PEMs.
install -m 0644 "$L/cert.pem"    "$TMP/cert.pem"
install -m 0600 "$L/privkey.pem" "$TMP/privkey.pem"
awk -v dir="$TMP" '/-----BEGIN CERTIFICATE-----/{n++} {print > (dir "/le-chain-" n ".pem")}' "$L/chain.pem"

# 2) Verify: every PEM parses, the leaf's pubkey matches the private key,
#    the chain verifies against the leaf, and the leaf has >24h left.
#    Chain length is deliberately NOT checked (§6: "任意枚数として").
for f in "$TMP"/*.pem; do
    openssl x509 -in "$f" -noout 2>/dev/null || openssl pkey -in "$f" -noout
done

leaf_pub="$(openssl x509 -in "$TMP/cert.pem" -noout -pubkey)"
key_pub="$(openssl pkey -in "$TMP/privkey.pem" -pubout)"
if [ "$leaf_pub" != "$key_pub" ]; then
    echo "FATAL: leaf certificate does not match private key, aborting deploy" >&2
    exit 1
fi

cat "$TMP"/le-chain-*.pem > "$TMP/.bundle"
# Treat the last supplied intermediate as a temporary trust anchor. This
# verifies the issued leaf/intermediate signatures for both staging and
# production without depending on the host trust store trusting LE staging.
if ! openssl verify -partial_chain -trusted "$TMP/.bundle" "$TMP/cert.pem" >/dev/null; then
    echo "FATAL: chain verification failed, aborting deploy" >&2
    exit 1
fi

if ! openssl x509 -in "$TMP/cert.pem" -noout -checkend 86400; then
    echo "FATAL: newly issued certificate expires within 24h, aborting deploy" >&2
    exit 1
fi

# 3) Atomic-ish switch: drop old chain PEMs, move new leaf/key/chain into
#    place. mv within the same volume is atomic per-file on typical Linux
#    filesystems; the .reload-marker write below is the actual commit point
#    strongswan's sidecar acts on.
rm -f "$SWAN/x509ca/le-chain-"*.pem
mv "$TMP/cert.pem"       "$SWAN/x509/cert.pem"
mv "$TMP/privkey.pem"    "$SWAN/private/privkey.pem"
mv "$TMP"/le-chain-*.pem "$SWAN/x509ca/"

# 4) Completion marker (serial). The strongswan sidecar watches this file's
#    contents, runs `swanctl --load-creds --clear --noprompt` on change, and
#    `swanctl --list-certs` can be used to confirm the new serial is loaded.
openssl x509 -in "$SWAN/x509/cert.pem" -noout -serial > "$SWAN/.reload-marker"

echo "deploy-hook: switched to new certificate ($(cat "$SWAN/.reload-marker"))"

# NOTE: nginx does NOT need a signal here — it reloads on its own 6h timer
# from the separate le-certs volume (docs/containerization-migration.md §6),
# decoupled from this swanctl-creds conversion.
