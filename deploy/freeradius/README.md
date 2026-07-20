# deploy/freeradius/

Config fragments for the `freeradius` compose service, built from the
official `freeradius/freeradius-server` image. This directory is
intentionally **not** a full `/etc/raddb` tree — see
`docs/containerization-migration.md` §2, §3, §8, §13 for the surrounding
design (network path, secret injection, radcheck upsert contract).

## Files and where they mount

Mount these as **individual file/symlink binds** onto the stock image's
`/etc/raddb`, leaving everything else (dictionary, `mods-available/mschap`,
`mods-enabled/mschap`, `mods-enabled/eap` symlink, `policy.d/*`,
`radiusd.conf`, etc.) as shipped by the image:

| Host path | Container path | Why |
|---|---|---|
| `clients.conf` | `/etc/raddb/clients.conf` | Full replacement — only the docker bridge (strongSwan) is a valid NAS |
| `mods-available/sql` | `/etc/raddb/mods-available/sql` | rlm_sql config for the `radius` PostgreSQL DB |
| `mods-enabled/sql` | `/etc/raddb/mods-enabled/sql` | Symlink enabling the sql module (not enabled by default in the base image) |
| `mods-available/eap` | `/etc/raddb/mods-available/eap` | Overrides stock eap config: `default_eap_type = mschapv2`. The base image's `mods-enabled/eap` already symlinks here, so no separate `mods-enabled/eap` bind is needed |
| `sites-enabled/default` | `/etc/raddb/sites-enabled/default` | Full replacement (real file, not a symlink) — minimized virtual server: EAP-MSCHAPv2 in, `sql` for check items, no accounting/proxy |

`mods-enabled/sql` in this directory is a real symlink (`sql -> ../mods-available/sql`)
checked into the repo; bind-mounting it preserves that relationship inside the
container.

## Why EAP-MSCHAPv2 without an outer TLS tunnel

strongSwan's IKEv2 clients (native Windows/macOS/iOS/Android VPN profiles)
authenticate with `eap-mschapv2` directly — IKE's own Diffie-Hellman +
server-certificate exchange already gives the EAP conversation
confidentiality, so no PEAP/TTLS wrapper is configured. `strongswan`'s
`eap-radius` plugin (owned by another agent's Dockerfile, not this directory)
just forwards the client's EAP conversation to freeRADIUS over RADIUS/UDP;
freeRADIUS terminates the actual MSCHAPv2 exchange against `radcheck`.

## Required env vars (secrets — never hardcoded in these files)

| Var | Used in | Purpose |
|---|---|---|
| `RADIUS_CLIENT_SUBNET` | `clients.conf` (`$ENV{RADIUS_CLIENT_SUBNET}`) | CIDR of the docker bridge that strongSwan's traffic appears to originate from (e.g. `172.18.0.0/16`) — freeRADIUS sees the bridge gateway IP, not strongSwan's host IP, since strongSwan runs with `network_mode: host` |
| `RADIUS_SHARED_SECRET` | `clients.conf` (`$ENV{RADIUS_SHARED_SECRET}`) | Must match the `secret` configured in strongSwan's `eap-radius` plugin |
| `RADIUS_DB_PASSWORD` | `mods-available/sql` (`$ENV{RADIUS_DB_PASSWORD}`) | Password for the `freeradius` PostgreSQL role (SELECT-only on `radcheck`, see `deploy/postgres/initdb/02-radius.sh`) |

`$ENV{...}` is native FreeRADIUS config-file syntax for reading the process
environment at startup — no `*_FILE` / Docker-secret indirection exists for
FreeRADIUS config files themselves (unlike `web/index.php`), so the compose
service definition must inject these as plain env vars (from Docker secrets
or otherwise) rather than mounting secret files directly into `/etc/raddb`.

## Schema assumption

`mods-available/sql` only queries `radcheck` (NT-Password check items). There
is no `radreply` / `radgroupcheck` / `radgroupreply` / `radusergroup` /
`radacct` table in this deployment's `radius` DB — those query slots are
explicitly set to `""` to disable them rather than left to error against
missing tables. If group-based RADIUS reply attributes are ever needed,
extend `deploy/postgres/initdb/02-radius.sh` and this file together.

## Not validated here

No local FreeRADIUS install was available to run `radiusd -XC` (config
check) against these files. Review carefully and run `radiusd -XC` (or start
the container with `-X` for verbose debug) as part of Phase 2 smoke testing
before relying on this in the acceptance tests (`docs/containerization-migration.md`
§11).
