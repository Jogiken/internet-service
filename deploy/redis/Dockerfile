# Keep the official Redis runtime and entrypoint, while applying Debian
# security updates that are newer than the currently published Redis 7 image.
FROM redis:7@sha256:c6eabf748fc7a61dbb5a705c78bcf3d6377b1127a97d0ce965c11c44ba46896f

RUN apt-get update \
 && apt-get upgrade -y --no-install-recommends \
 && rm -rf /var/lib/apt/lists/*
