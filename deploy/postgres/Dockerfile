# Keep the official PostgreSQL runtime and entrypoint, while applying Debian
# security updates that are newer than the currently published PostgreSQL 16 image.
FROM postgres:16@sha256:1a6ab3f5345eb6dbe04a1349529caabdb0ab09293a09590fad07b2246bfa4b54

RUN apt-get update \
 && apt-get upgrade -y --no-install-recommends \
 && rm -rf /var/lib/apt/lists/*
