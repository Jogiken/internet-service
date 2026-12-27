# deploy/strongswan/Dockerfile
#
# Build the first upstream release containing the September 2026 security
# fixes (including CVE-2026-78135). Alpine 3.24 currently packages 6.0.x, so
# use the verified upstream source archive instead of the distro package.
FROM alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6 AS builder
ARG STRONGSWAN_VERSION=6.1.0
ARG STRONGSWAN_SHA256=fe6c97481298767213cfc2e9a1da29fdd8018d481ff4cb9cf0283099654f20d4
RUN apk add --no-cache build-base linux-headers curl bzip2 openssl-dev gmp-dev curl-dev libcap-dev
RUN curl --fail --show-error --location --proto '=https' --tlsv1.2 \
      -o /tmp/strongswan.tar.bz2 "https://download.strongswan.org/strongswan-${STRONGSWAN_VERSION}.tar.bz2" \
 && echo "${STRONGSWAN_SHA256}  /tmp/strongswan.tar.bz2" | sha256sum -c - \
 && mkdir /src \
 && tar -xjf /tmp/strongswan.tar.bz2 -C /src --strip-components=1
WORKDIR /src
RUN ./configure --prefix=/usr --sysconfdir=/etc \
      --libexecdir=/usr/lib/strongswan --disable-static \
      --with-user=ipsec --with-group=ipsec \
      --with-capabilities=libcap \
      --enable-charon --enable-swanctl --enable-vici --enable-kernel-netlink \
      --enable-socket-default --enable-eap-identity --enable-eap-mschapv2 \
      --enable-eap-radius --enable-openssl --enable-pem --enable-pkcs1 \
      --enable-pubkey --enable-x509 --enable-random --enable-nonce \
      --enable-aes --enable-sha2 --enable-gmp --enable-constraints \
 && make -j2 \
 && make DESTDIR=/out install

FROM alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6
RUN apk add --no-cache openssl ca-certificates bash libcurl gmp libcap \
	&& addgroup -S -g 4242 ipsec \
	&& adduser -S -D -H -h /var/empty -s /sbin/nologin -G ipsec ipsec \
 && mkdir -p /run/vici \
             /etc/swanctl/x509 /etc/swanctl/x509ca /etc/swanctl/private /etc/swanctl/conf.d
COPY --from=builder /out/ /

COPY strongswan.conf     /etc/strongswan.conf
COPY swanctl.conf.tpl    /etc/swanctl/swanctl.conf.tpl
COPY entrypoint.sh       /entrypoint.sh
RUN chmod +x /entrypoint.sh

ENTRYPOINT ["/entrypoint.sh"]
