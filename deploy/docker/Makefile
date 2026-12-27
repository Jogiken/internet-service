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
	@echo "targets: secrets-init  config-init  check-config  migrate-security-roles  up  down  restart  logs  ps  init-cert"

.PHONY: config-init
config-init:
	@[ -f .env ] || { cp .env.example .env; echo "created .env from .env.example — edit it before 'make up'"; }
	@[ -f config.yaml ] || { cp config.yaml.example config.yaml; \
	  echo "created config.yaml from config.yaml.example — fill in the CHANGE_ME values (public_ips, external_interface) before 'make up'."; \
	  echo "Leave postgres.dsn / redis.password EMPTY: they are injected via Docker secrets (PBA_PG_DSN_FILE / PBA_REDIS_PASSWORD_FILE); a direct value in config.yaml would override the secret."; }

.PHONY: check-config
check-config: config-init
	@if grep -Eq '^(ACME_DOMAIN|ACME_EMAIL|WEB_OPENAM_URL)=.*example\.' .env; then \
	  echo "FATAL: replace the example ACME/OpenAM values in .env" >&2; exit 1; fi
	@if grep -Eq '^[[:space:]]*-[[:space:]]*"?203\.0\.113\.' config.yaml; then \
	  echo "FATAL: replace the TEST-NET public_ips in config.yaml" >&2; exit 1; fi
	@env_prefix="$$(sed -n 's/^VPN_PREFIX=//p' .env)"; \
	 yaml_prefix="$$(sed -n 's/^[[:space:]]*vpn_prefix:[[:space:]]*"\([^"]*\)".*/\1/p' config.yaml)"; \
	 [ -n "$$env_prefix" ] && [ "$$env_prefix" = "$$yaml_prefix" ] || { \
	   echo "FATAL: VPN_PREFIX in .env must exactly match vpn_prefix in config.yaml" >&2; exit 1; }
	@backend_gateway="$$(sed -n 's/^VPN_BACKEND_GATEWAY=//p' .env)"; \
	 radius_source="$$(sed -n 's|^RADIUS_CLIENT_SUBNET=||p' .env)"; \
	 [ "$$radius_source" = "$$backend_gateway/32" ] || { \
	   echo "FATAL: RADIUS_CLIENT_SUBNET must be VPN_BACKEND_GATEWAY/32" >&2; exit 1; }

# ---------------------------------------------------------------------------
# secrets-init: generate every Docker-secret file and derived env-var file
# under ./secrets/ (gitignored). Canonical random values are never
# overwritten; derived DSNs/env files are atomically regenerated.
#
# Canonical raw secrets (random bytes/passwords):
#   pg_root_password, pba_db_password, radius_db_password, web_db_password,
#   grafana_db_password, monitoring_db_password, the three Redis ACL
#   passwords, pba_api_token, radius_shared_secret, grafana_admin_password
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
	         grafana_db_password monitoring_db_password \
	         pba_redis_password web_redis_password redis_exporter_password \
	         pba_api_token radius_shared_secret grafana_admin_password; do \
	  if [ ! -s "secrets/$$f" ]; then \
		    openssl rand -hex 32 > "secrets/$$f"; \
	    echo "generated secrets/$$f"; \
	  else \
	    echo "secrets/$$f already exists, skipping"; \
	  fi; \
	done
	@umask 077; \
	pba_password="$$(cat secrets/pba_db_password)"; \
	case "$$pba_password" in *[!A-Za-z0-9._~-]*) echo "FATAL: pba_db_password contains URI-unsafe bytes; rotate it before generating pba_pg_dsn" >&2; exit 1;; esac; \
	printf 'postgres://pba:%s@postgres:5432/pba?sslmode=disable&connect_timeout=5\n' "$$pba_password" > secrets/pba_pg_dsn.tmp; \
	mv secrets/pba_pg_dsn.tmp secrets/pba_pg_dsn
	@umask 077; \
	web_password="$$(cat secrets/web_db_password)"; \
	case "$$web_password" in *[!A-Za-z0-9._~-]*) echo "FATAL: web_db_password contains URI-unsafe bytes; rotate it before generating web_pg_connstr" >&2; exit 1;; esac; \
	printf 'postgres://web:%s@postgres:5432/radius?sslmode=disable&connect_timeout=5\n' "$$web_password" > secrets/web_pg_connstr.tmp; \
	mv secrets/web_pg_connstr.tmp secrets/web_pg_connstr
	@umask 077; \
	{ \
	    printf 'PBA_DB_PASSWORD=%s\n'    "$$(cat secrets/pba_db_password)"; \
	    printf 'RADIUS_DB_PASSWORD=%s\n' "$$(cat secrets/radius_db_password)"; \
	    printf 'WEB_DB_PASSWORD=%s\n'    "$$(cat secrets/web_db_password)"; \
	    printf 'GRAFANA_DB_PASSWORD=%s\n' "$$(cat secrets/grafana_db_password)"; \
	    printf 'MONITORING_DB_PASSWORD=%s\n' "$$(cat secrets/monitoring_db_password)"; \
	  } > secrets/postgres.env.tmp; \
	mv secrets/postgres.env.tmp secrets/postgres.env
	@umask 077; \
	{ \
	    printf 'RADIUS_SHARED_SECRET=%s\n' "$$(cat secrets/radius_shared_secret)"; \
	    printf 'RADIUS_DB_PASSWORD=%s\n'   "$$(cat secrets/radius_db_password)"; \
	  } > secrets/freeradius.env.tmp; \
	mv secrets/freeradius.env.tmp secrets/freeradius.env
	@umask 077; \
	printf 'GF_DATASOURCE_PG_PASSWORD=%s\n' "$$(cat secrets/grafana_db_password)" > secrets/grafana.env.tmp; \
	mv secrets/grafana.env.tmp secrets/grafana.env
	@umask 077; \
	monitor_password="$$(cat secrets/monitoring_db_password)"; \
	case "$$monitor_password" in *[!A-Za-z0-9._~-]*) echo "FATAL: monitoring_db_password contains URI-unsafe bytes; rotate it" >&2; exit 1;; esac; \
	printf 'postgresql://monitoring:%s@postgres:5432/pba?sslmode=disable&connect_timeout=5\n' "$$monitor_password" > secrets/postgres_exporter_dsn.tmp; \
	mv secrets/postgres_exporter_dsn.tmp secrets/postgres_exporter_dsn
	@echo "secrets ready under ./secrets/ (gitignored). Review before 'make up'."

.PHONY: preflight
preflight:
	@ver="$$(docker version --format '{{.Server.Version}}')"; major="$${ver%%.*}"; \
	  [ "$$major" -ge 28 ] || { echo "FATAL: Docker Engine >= 28 is required (found $$ver)" >&2; exit 1; }

.PHONY: up
up: preflight check-config secrets-init
	$(COMPOSE) up -d
	$(MAKE) migrate-security-roles

# Idempotent and also required for volumes created before the dedicated
# Grafana/monitoring roles were introduced. Passwords are read from the
# postgres container's generated env_file and never appear in argv.
.PHONY: migrate-security-roles
migrate-security-roles: secrets-init
	$(COMPOSE) exec -T postgres /opt/pba-migrations/20261005-security-roles.sh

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
init-cert: preflight check-config secrets-init
	$(COMPOSE) up -d postgres redis pba-controller pba-agent strongswan freeradius web nginx
	@staging_flag=""; \
	if [ "$(CERTBOT_STAGING)" = "1" ]; then staging_flag="--staging"; fi; \
	$(COMPOSE) run --rm --entrypoint certbot certbot certonly \
	  --webroot -w /var/www/certbot \
	  -d "$${ACME_DOMAIN:?set ACME_DOMAIN in .env}" \
	  -m "$${ACME_EMAIL:?set ACME_EMAIL in .env}" \
	  --agree-tos --no-eff-email --key-type ecdsa $$staging_flag
	$(COMPOSE) run --rm -e RENEWED_LINEAGE="/etc/letsencrypt/live/$${ACME_DOMAIN}" --entrypoint /deploy-hook.sh certbot
	$(COMPOSE) up -d certbot
	$(COMPOSE) restart nginx strongswan
	@if [ "$(CERTBOT_STAGING)" = "1" ]; then \
	  echo "issued a STAGING (untrusted) certificate. Verify end-to-end, then run:"; \
	  echo "  make init-cert CERTBOT_STAGING=0"; \
	else \
	  echo "issued a PRODUCTION certificate."; \
	fi
