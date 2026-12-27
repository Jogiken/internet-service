# Keep the official Nginx runtime and entrypoint, while applying Debian
# security updates that are newer than the currently published stable image.
FROM nginx:stable@sha256:b972f831f200b19ef0767938224f9711e74cd783718738cd7405d5cabf75c442

RUN apt-get update \
 && apt-get upgrade -y --no-install-recommends \
 && rm -rf /var/lib/apt/lists/*
