# deploy/certbot/Dockerfile
#
# certbot/certbot is Alpine-based already. We add openssl explicitly (used
# heavily by deploy-hook.sh: x509/pkey parsing, key-match check, chain
# verify) rather than relying on it being pulled in transitively by
# certbot's own cryptography dependency.

FROM certbot/certbot:latest@sha256:f70ad0adbb7e117f0fe42a63c553f28ea451edabc0148757b6efcd9735acaa20

USER root
RUN apk upgrade --no-cache \
 && apk add --no-cache openssl bash \
 && python -m pip install --no-cache-dir --upgrade 'urllib3==2.8.0' \
 && python -m pip check \
 && python -m pip uninstall -y pip setuptools

COPY deploy-hook.sh /deploy-hook.sh
COPY entrypoint.sh  /entrypoint.sh
RUN chmod +x /deploy-hook.sh /entrypoint.sh

ENTRYPOINT ["/entrypoint.sh"]
