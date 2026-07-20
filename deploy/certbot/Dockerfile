# deploy/certbot/Dockerfile
#
# certbot/certbot is Alpine-based already. We add openssl explicitly (used
# heavily by deploy-hook.sh: x509/pkey parsing, key-match check, chain
# verify) rather than relying on it being pulled in transitively by
# certbot's own cryptography dependency.

FROM certbot/certbot:latest
# TODO(ops): pin to digest before production (§9).

USER root
RUN apk add --no-cache openssl bash

COPY deploy-hook.sh /deploy-hook.sh
COPY entrypoint.sh  /entrypoint.sh
RUN chmod +x /deploy-hook.sh /entrypoint.sh

ENTRYPOINT ["/entrypoint.sh"]
