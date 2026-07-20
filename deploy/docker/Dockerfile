# deploy/docker/Dockerfile
#
# Multi-stage build producing two runtime targets from the same pba-manager
# binary: `controller` (control plane, non-root, minimal) and `agent`
# (data plane; needs nft/ip from iproute2, runs in the host network
# namespace with NET_ADMIN). See docs/containerization-migration.md §2, §9.
#
# Build (context MUST be the repository root, so go.mod/cmd/internal are
# visible):
#   docker build -f deploy/docker/Dockerfile --target controller -t pba-controller .
#   docker build -f deploy/docker/Dockerfile --target agent      -t pba-agent .
#
# NOTE: as of 2026-07-20 cmd/pba-manager/main.go only implements the
# `init-redis` / `allocate` / `release` / `list` / `reconcile` / `daemon`
# subcommands (Phase 1's `controller` / `agent` split is owned by another
# workstream and not landed yet). This Dockerfile still builds successfully
# today (go build doesn't care that "controller"/"agent" aren't registered
# cobra commands yet) — only `docker run ... controller|agent` would fail at
# runtime until Phase 1 lands. That's expected and does not block Phase 2b/3.

FROM golang:1.25-alpine AS builder
# TODO(ops): pin to a digest (golang:1.25-alpine@sha256:...) once the base
# image is finalized for production; track bumps via explicit PRs (§9).
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -o /out/pba-manager ./cmd/pba-manager/

# ---------------------------------------------------------------------------
# controller: control-plane only. No nft/ip tooling needed; runs as a
# non-root user. Listens on 0.0.0.0:9102 inside the container; compose
# publishes that as 127.0.0.1:9102 on the host only (§3).
# ---------------------------------------------------------------------------
FROM alpine:3.20 AS controller
# TODO(ops): pin to digest, see note above.
RUN apk add --no-cache ca-certificates \
 && addgroup -S pba && adduser -S -G pba -H -h /nonexistent pba \
 && mkdir -p /etc/pba-manager && chown -R pba:pba /etc/pba-manager
COPY --from=builder /out/pba-manager /usr/local/bin/pba-manager
USER pba:pba
ENTRYPOINT ["/usr/local/bin/pba-manager"]
CMD ["controller", "--config", "/etc/pba-manager/config.yaml"]

# ---------------------------------------------------------------------------
# agent: data-plane. Needs nftables/iproute2 to rewrite host nftables from
# inside network_mode: host. Runs as root because `nft` manipulation of the
# host netns requires it; the compensating control is cap_drop ALL +
# cap_add NET_ADMIN only, plus no-new-privileges, at the compose level (§9).
# ---------------------------------------------------------------------------
FROM alpine:3.20 AS agent
# TODO(ops): pin to digest, see note above.
RUN apk add --no-cache ca-certificates nftables iproute2 \
 && mkdir -p /etc/pba-manager
COPY --from=builder /out/pba-manager /usr/local/bin/pba-manager
ENTRYPOINT ["/usr/local/bin/pba-manager"]
CMD ["agent", "--config", "/etc/pba-manager/config.yaml"]
