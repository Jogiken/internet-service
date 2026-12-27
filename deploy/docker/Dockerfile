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
# The binary includes both the controller and agent subcommands used by the
# split production deployment below.

FROM golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef AS builder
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
FROM alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6 AS controller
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
FROM alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6 AS agent
RUN apk add --no-cache ca-certificates nftables iproute2 conntrack-tools \
	&& addgroup -S -g 4242 ipsec \
 && mkdir -p /etc/pba-manager
COPY --from=builder /out/pba-manager /usr/local/bin/pba-manager
ENTRYPOINT ["/usr/local/bin/pba-manager"]
CMD ["agent", "--config", "/etc/pba-manager/config.yaml"]
