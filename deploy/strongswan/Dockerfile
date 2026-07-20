# deploy/strongswan/Dockerfile
#
# strongSwan charon, run with network_mode: host + cap_add NET_ADMIN
# (docs/containerization-migration.md §2, §9). No official strongSwan image
# exists, so this builds from Alpine's `strongswan` package.

FROM alpine:3.20
# TODO(ops): pin to digest before production (§9).

RUN apk add --no-cache strongswan openssl ca-certificates bash \
 && mkdir -p /run/vici \
             /etc/swanctl/x509 /etc/swanctl/x509ca /etc/swanctl/private /etc/swanctl/conf.d

COPY strongswan.conf     /etc/strongswan.conf
COPY swanctl.conf.tpl    /etc/swanctl/swanctl.conf.tpl
COPY entrypoint.sh       /entrypoint.sh
RUN chmod +x /entrypoint.sh

ENTRYPOINT ["/entrypoint.sh"]
