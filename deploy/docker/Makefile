# deploy/docker/Makefile
# Convenience targets for the containerized VPN stack.
# docs/containerization-migration.md §6 (cert bootstrap), §8 (secrets).

# Load .env (if present) so ACME_DOMAIN/ACME_EMAIL etc. are available to the
# shell recipes below (docker compose loads .env itself for interpolation
# inside docker-compose.yml; `make` does not do that automatically).
ifneq (,$(wildcard .env))
include .env
export
endif

COMPOSE := docker compose

.PHONY: help
help:
	@echo "targets: secrets-init  config-init  up  down  restart  logs  ps  init-cert"

.PHONY: config-init
config-init:
	@[ -f .env ] || { cp .env.example .env; echo "created .env from .env.example — edit it before 'make up'"; }
	@[ -f config.yaml ] || { cp config.yaml.example config.yaml; \
	  echo "created config.yaml from config.yaml.example — fill in the CHANGE_ME values (public_ips, external_interface) before 'make up'."; \
	  echo "Leave postgres.dsn / redis.password EMPTY: they are injected via Docker secrets (PBA_PG_DSN_FILE / PBA_REDIS_PASSWORD_FILE); a direct value in config.yaml would override the secret."; }

# ---------------------------------------------------------------------------
# secrets-init: generate every Docker-secret file and derived env-var file
# under ./secrets/ (gitignored). Idempotent — never overwrites an existing
# file, so re-running after a partial setup is safe.
#
# Canonical raw secrets (random bytes/passwords):
#   pg_root_password, pba_db_password, radius_db_password, web_db_password,
#   redis_password, pba_api_token, radius_shared_secret, grafana_admin_password
#
# Derived from the canonical ones above (kept in sync automatically instead
# of being separately random, so e.g. the `pba` PostgreSQL role's password
# always matches the DSN pba-controller and Grafana's datasource use):
#   pba_pg_dsn, web_pg_connstr        (Docker-secret files, *_FILE consumers)
#   postgres.env, freeradius.env, grafana.env   (env_file wrappers for
#                                                 upstream configs with no
#                                                 *_FILE support — see
#                                                 docker-compose.yml comments)
# ---------------------------------------------------------------------------
.PHONY: secrets-init
secrets-init:
	@mkdir -p secrets
	@umask 077; \
	for f in pg_root_password pba_db_password radius_db_password web_db_password \
	         redis_password pba_api_token radius_shared_secret grafana_admin_password; do \
	  if [ ! -s "secrets/$$f" ]; then \
	    openssl rand -base64 32 > "secrets/$$f"; \
	    echo "generated secrets/$$f"; \
	  else \
	    echo "secrets/$$f already exists, skipping"; \
	  fi; \
	done
	@umask 077; \
	if [ ! -s secrets/pba_pg_dsn ]; then \
	  printf 'postgres://pba:%s@postgres:5432/pba?sslmode=disable\n' \
	    "$$(cat secrets/pba_db_password)" > secrets/pba_pg_dsn; \
	  echo "generated secrets/pba_pg_dsn"; \
	fi
	@umask 077; \
	if [ ! -s secrets/web_pg_connstr ]; then \
	  printf 'postgres://web:%s@postgres:5432/radius?sslmode=disable\n' \
	    "$$(cat secrets/web_db_password)" > secrets/web_pg_connstr; \
	  echo "generated secrets/web_pg_connstr"; \
	fi
	@umask 077; \
	if [ ! -s secrets/postgres.env ]; then \
	  { \
	    printf 'PBA_DB_PASSWORD=%s\n'    "$$(cat secrets/pba_db_password)"; \
	    printf 'RADIUS_DB_PASSWORD=%s\n' "$$(cat secrets/radius_db_password)"; \
	    printf 'WEB_DB_PASSWORD=%s\n'    "$$(cat secrets/web_db_password)"; \
	  } > secrets/postgres.env; \
	  echo "generated secrets/postgres.env"; \
	fi
	@umask 077; \
	if [ ! -s secrets/freeradius.env ]; then \
	  { \
	    printf 'RADIUS_SHARED_SECRET=%s\n' "$$(cat secrets/radius_shared_secret)"; \
	    printf 'RADIUS_DB_PASSWORD=%s\n'   "$$(cat secrets/radius_db_password)"; \
	  } > secrets/freeradius.env; \
	  echo "generated secrets/freeradius.env"; \
	fi
	@umask 077; \
	if [ ! -s secrets/grafana.env ]; then \
	  printf 'GF_DATASOURCE_PG_PASSWORD=%s\n' "$$(cat secrets/pba_db_password)" > secrets/grafana.env; \
	  echo "generated secrets/grafana.env"; \
	fi
	@echo "secrets ready under ./secrets/ (gitignored). Review before 'make up'."

.PHONY: up
up: config-init secrets-init
	$(COMPOSE) up -d

.PHONY: down
down:
	$(COMPOSE) down

.PHONY: restart
restart:
	$(COMPOSE) restart

.PHONY: logs
logs:
	$(COMPOSE) logs -f

.PHONY: ps
ps:
	$(COMPOSE) ps

# ---------------------------------------------------------------------------
# init-cert: first-time Let's Encrypt issuance (docs/containerization-migration.md §6).
#   1. bring up nginx (its entrypoint auto-selects the HTTP-only template
#      when no certificate exists yet — deploy/nginx/README.md).
#   2. certbot certonly --webroot, against staging by default.
#   3. run the deploy-hook once by hand to populate swanctl-creds.
#   4. restart nginx (picks up the new cert on its next 6h/immediate check)
#      and strongswan (picks up the .reload-marker via its sidecar loop).
#
# Re-run with CERTBOT_STAGING=0 for a real (trusted) certificate once the
# staging run has been verified end-to-end.
# ---------------------------------------------------------------------------
CERTBOT_STAGING ?= 1

.PHONY: init-cert
init-cert: config-init secrets-init
	$(COMPOSE) up -d postgres redis pba-controller pba-agent strongswan freeradius web nginx
	@staging_flag=""; \
	if [ "$(CERTBOT_STAGING)" = "1" ]; then staging_flag="--staging"; fi; \
	$(COMPOSE) run --rm --entrypoint certbot certbot certonly \
	  --webroot -w /var/www/certbot \
	  -d "$${ACME_DOMAIN:?set ACME_DOMAIN in .env}" \
	  -m "$${ACME_EMAIL:?set ACME_EMAIL in .env}" \
	  --agree-tos --no-eff-email --key-type ecdsa $$staging_flag
	$(COMPOSE) run --rm --entrypoint /deploy-hook.sh certbot
	$(COMPOSE) up -d certbot
	$(COMPOSE) restart nginx strongswan
	@if [ "$(CERTBOT_STAGING)" = "1" ]; then \
	  echo "issued a STAGING (untrusted) certificate. Verify end-to-end, then run:"; \
	  echo "  make init-cert CERTBOT_STAGING=0"; \
	else \
	  echo "issued a PRODUCTION certificate."; \
	fi
