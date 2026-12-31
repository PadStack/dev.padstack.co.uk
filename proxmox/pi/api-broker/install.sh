#!/usr/bin/env bash
set -euo pipefail
SOURCE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
[[ ${EUID} -eq 0 ]] || { echo 'run inside LXC 103 as root' >&2; exit 1; }
install -d -m 0755 /opt/padstack/pi-api-broker
install -m 0644 "${SOURCE_DIR}/opencode_broker.py" /opt/padstack/pi-api-broker/opencode_broker.py
install -m 0644 "${SOURCE_DIR}/opencode-broker.service" /etc/systemd/system/opencode-broker.service
systemctl daemon-reload
systemctl enable --now opencode-broker.service
systemctl is-active --quiet opencode-broker.service
