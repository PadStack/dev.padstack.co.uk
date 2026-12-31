#!/usr/bin/env bash
# Launch one isolated worker without placing secrets in its command line.
set -euo pipefail
: "${PI_WORKER_USER_UUID:?missing user UUID}"
: "${PI_WORKER_PROJECT_ID:?missing project UUID}"
: "${PI_WORKER_PORT:?missing worker port}"
: "${PI_WORKER_ACCESS_TOKEN:?missing worker access token}"
export PI_WEB_ACCESS_TOKEN="${PI_WORKER_ACCESS_TOKEN}"
export OPENCODE_API_KEY="${PI_WORKER_ACCESS_TOKEN}"
export PI_WORKSPACE=/workspace
exec /opt/padstack/pi-runtime/bin/bwrap \
  --unshare-all --share-net --die-with-parent \
  --ro-bind / / \
  --tmpfs /var/lib/padstack/projects \
  --bind "/var/lib/padstack/projects/${PI_WORKER_PROJECT_ID}" /workspace \
  --tmpfs /var/lib/pi-workers \
  --bind "/var/lib/pi-workers/${PI_WORKER_USER_UUID}" /home/pi \
  --tmpfs /tmp \
  --proc /proc \
  --dev /dev \
  --chdir /workspace \
  --setenv HOME /home/pi \
  --setenv PI_WORKSPACE /workspace \
  --setenv PI_WEB_PI_COMMAND /opt/padstack/pi-runtime/bin/pi \
  /opt/padstack/pi-runtime/bin/node \
  /opt/padstack/pi-web/build/server/server.js \
  --host 192.168.4.203 --port "${PI_WORKER_PORT}"
