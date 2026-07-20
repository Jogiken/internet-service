# deploy/postgres/initdb/

`/docker-entrypoint-initdb.d/*.sh` scripts for the official `postgres`
image. See `docs/containerization-migration.md` §2, §7, §8.

## When these run

The official postgres entrypoint runs everything under
`/docker-entrypoint-initdb.d/` **exactly once**, only the very first time the
container starts against a **completely empty** `PGDATA` (empty volume).
They never run again once the volume has been initialized — including after
a `docker compose down && up` cycle against the same volume.

- `01-pba.sh` — creates role `pba` + database `pba`, applies
  `schema/pba_sessions.sql` (expected mounted at
  `/docker-entrypoint-initdb.d/sql/pba_sessions.sql` — that subdirectory
  path means the entrypoint's own top-level `*.sh`/`*.sql` auto-run glob
  does **not** also execute it separately; it's only applied via the
  explicit `psql -f` call inside `01-pba.sh`).
- `02-radius.sh` — creates roles `freeradius` (read-only) and `web`
  (read/write), database `radius`, table `radcheck` with
  `UNIQUE(username, attribute)`.

## Restore is a separate path — not initdb

Per §7, migrating existing data (from the current VM's PostgreSQL) is done
with an explicit `pg_dump` / `pg_restore` against an **already-initialized**
volume where these scripts have already run once (creating the roles/schema)
or, if restoring onto a fresh volume, these scripts still run first to
create the roles/schema/table shape, and the dump is then restored into the
already-created `pba` / `radius` databases (`pg_restore --data-only` or
equivalent, matching the target schema these scripts create). Do not expect
these `initdb.d` scripts themselves to perform a restore — they only handle
the empty-volume bootstrap case. After any restore, verify row counts,
indexes, timezones, and that no `pba_sessions` row has `disconnected_at IS
NULL` left over from the old system (§7: all sessions must be cleanly closed
before cutover).

## Required env vars

| Var | Role created | Notes |
|---|---|---|
| `POSTGRES_PASSWORD` | superuser (`POSTGRES_USER`, default `postgres`) | Handled entirely by the official postgres image itself, not by these scripts |
| `PBA_DB_PASSWORD` | `pba` | Owns `pba` DB / `pba_sessions` table. Matches the Go side's Postgres DSN (owned by another agent) |
| `RADIUS_DB_PASSWORD` | `freeradius` | SELECT-only on `radcheck`. Matches `RADIUS_DB_PASSWORD` referenced in `deploy/freeradius/mods-available/sql` |
| `WEB_DB_PASSWORD` | `web` | SELECT/INSERT/UPDATE/DELETE on `radcheck`. **Not in the original 3-var contract list** — added because giving `web` and `freeradius` distinct least-privilege roles requires two different passwords. `WEB_PG_CONNSTR` (the already-agreed env var `web/index.php` reads) must embed this same value, e.g. `postgres://web:<WEB_DB_PASSWORD>@postgres:5432/radius?sslmode=disable` |

No password value appears literally in either script; both use psql's
`\getenv` (PostgreSQL 10+) to read the corresponding env var directly at
runtime and interpolate it as a quoted SQL literal via `:'varname'`.
`*_FILE` (Docker secret) indirection, if used, must be resolved into the
plain env var before these scripts run — the same convention the official
postgres image itself uses for `POSTGRES_PASSWORD_FILE`.

## Not validated here

No local PostgreSQL install was available to actually run these scripts
against a real server. Reviewed by hand for `psql`/SQL syntax; recommend
running `docker compose up postgres` against a throwaway volume as part of
Phase 2 smoke testing to confirm the roles, database, and grants come out as
intended, and that `web/index.php`'s `ON CONFLICT (username, attribute)`
upsert actually hits the `UNIQUE` constraint created here.
