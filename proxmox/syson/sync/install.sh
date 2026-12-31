#!/usr/bin/env bash
set -euo pipefail
SOURCE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
[[ ${EUID} -eq 0 ]] || { echo 'run inside LXC 104 as root' >&2; exit 1; }
install -d -m 0755 /opt/padstack/syson-sync
install -m 0644 "${SOURCE_DIR}/syson_sync.py" /opt/padstack/syson-sync/syson_sync.py
install -m 0644 "${SOURCE_DIR}/syson-sync.service" /etc/systemd/system/syson-sync.service
systemctl daemon-reload
systemctl enable --now syson-sync.service
systemctl is-active --quiet syson-sync.service
