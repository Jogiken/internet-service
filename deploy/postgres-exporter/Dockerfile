# Rebuild the latest upstream release with patched Go and x/* dependencies.
# The upstream v0.20.1 image was built with Go 1.26.4 and dependency versions
# affected by multiple fixed high-severity vulnerabilities.
FROM golang:1.26.12-alpine3.24@sha256:331a6c8bb44067c328e5bf9b1dece056b1583432ece8f14fd160166c12fc98ef AS builder

ARG POSTGRES_EXPORTER_VERSION=0.20.1
ARG POSTGRES_EXPORTER_COMMIT=867fbcac31cd18c143e244190ea9168cca069827
ARG POSTGRES_EXPORTER_SHA256=68a1bbc1a83ec17996d7d49bbad1457bb4b248e8071ccd497db48e8346564501

RUN apk add --no-cache ca-certificates curl tar \
 && curl --fail --show-error --location --proto '=https' --tlsv1.2 \
      -o /tmp/postgres-exporter.tar.gz \
      "https://github.com/prometheus-community/postgres_exporter/archive/${POSTGRES_EXPORTER_COMMIT}.tar.gz" \
 && echo "${POSTGRES_EXPORTER_SHA256}  /tmp/postgres-exporter.tar.gz" | sha256sum -c - \
 && mkdir /src \
 && tar -xzf /tmp/postgres-exporter.tar.gz -C /src --strip-components=1

WORKDIR /src
RUN go get \
      golang.org/x/crypto@v0.55.0 \
      golang.org/x/net@v0.57.0 \
      golang.org/x/text@v0.41.0 \
 && go mod tidy \
 && go mod verify \
 && CGO_ENABLED=0 go build -trimpath \
      -ldflags="-s -w -X github.com/prometheus/common/version.Version=${POSTGRES_EXPORTER_VERSION} -X github.com/prometheus/common/version.Revision=${POSTGRES_EXPORTER_COMMIT} -X github.com/prometheus/common/version.Branch=v${POSTGRES_EXPORTER_VERSION}" \
      -o /out/postgres_exporter ./cmd/postgres_exporter

FROM alpine:3.24@sha256:294b683cb724975bec92580e1e685676bd4b50bda910ddb8c51d4cabeaec77e6
RUN apk add --no-cache ca-certificates
COPY --from=builder /out/postgres_exporter /bin/postgres_exporter

EXPOSE 9187
USER 65534:65534
ENTRYPOINT ["/bin/postgres_exporter"]
