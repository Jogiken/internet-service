# Keep the official FreeRADIUS runtime and entrypoint, while applying Ubuntu
# security updates that are newer than the currently published image.
FROM freeradius/freeradius-server:latest@sha256:cc7fd136e7b03e7b332d94297530318e824a4ecfedbce54562cced723e71e812

RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y --no-install-recommends \
 && rm -rf /var/lib/apt/lists/*
