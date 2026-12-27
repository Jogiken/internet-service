# deploy/nginx/

Front-end for the VPN self-registration portal (`web` php-fpm service). See
`docs/containerization-migration.md` §2, §3, §6, §13.

## Files

- `nginx.conf` — main config (`server_tokens off`, includes `conf.d/*.conf`). Mount at `/etc/nginx/nginx.conf`.
- `fastcgi-php.snippet` — shared fastcgi params, `include`d by both templates below. Mount at `/etc/nginx/fastcgi-php.snippet`. Explicitly sets `fastcgi_param REMOTE_ADDR $remote_addr;` — never derives it from `X-Forwarded-For` (no trusted proxy in front of this nginx). This matters because `web/index.php` rate-limits on `REMOTE_ADDR`.
- `conf.d/http-only.conf.template` — bootstrap config, used **before** a Let's Encrypt certificate exists for `${ACME_DOMAIN}`. Serves only the ACME HTTP-01 challenge; every other request returns 503 so credentials are never sent over plaintext HTTP.
- `conf.d/tls.conf.template` — steady-state config, used **once** the certificate exists. Port 80 keeps serving ACME challenges (for renewal) and redirects everything else to 443; port 443 terminates TLS (`TLSv1.2`/`TLSv1.3` only, forward-secret ciphers) and proxies over the shared `php-socket` Unix socket.

## Expected startup contract (implemented by whoever owns the nginx
## container entrypoint / `docker-compose.yml` — not part of this directory)

Both `conf.d/*.conf.template` files use a single `${ACME_DOMAIN}` placeholder,
meant to be resolved with `envsubst` at container start and written to
`/etc/nginx/conf.d/default.conf`:

1. On container start, check whether
   `/etc/letsencrypt/live/${ACME_DOMAIN}/fullchain.pem` exists (on the
   `le-certs` volume).
2. If it does **not** exist: `envsubst '${ACME_DOMAIN}' < conf.d/http-only.conf.template > /etc/nginx/conf.d/default.conf`.
3. If it does exist: `envsubst '${ACME_DOMAIN}' < conf.d/tls.conf.template > /etc/nginx/conf.d/default.conf`.
4. After the first certbot issuance succeeds (§6 deploy-hook), re-render with
   the tls template and `nginx -s reload` (the periodic reload loop
   described in §6 already covers subsequent renewals).

`envsubst` must be restricted to `${ACME_DOMAIN}` only (e.g.
`envsubst '${ACME_DOMAIN}'`) so that nginx variables like `$host`,
`$remote_addr`, `$request_uri` in these templates are **not** substituted by
envsubst and remain literal nginx runtime variables.

## Volumes referenced

- `acme-webroot` → `/var/www/certbot` (read in both templates, written by the `certbot` container)
- `le-certs` → `/etc/letsencrypt` (read in `tls.conf.template`, written by the `certbot` container)
- `php-socket` → `/var/run/php-fpm` (shared only by nginx and php-fpm)
- web document root → `/var/www/html` (read-only mount of the `web` image's `index.php`, or a shared volume — decided by the `web`/`docker` owner; only `index.php` needs to be reachable there for `try_files`)

## Not validated here

No local `nginx` binary was available to run `nginx -t` against these files.
Reviewed carefully by hand; recommend running `nginx -t` inside the actual
container as part of Phase 2 smoke testing.
