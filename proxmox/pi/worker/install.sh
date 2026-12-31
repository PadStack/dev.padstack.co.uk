#!/usr/bin/env bash
# Install files only; create broker.env and start services explicitly afterwards.
set -euo pipefail

SOURCE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALL_DIR=/opt/padstack/pi-worker
SYSTEMD_DIR=/etc/systemd/system

if [[ ${EUID} -ne 0 ]]; then
  echo "run this installer as root inside LXC 103" >&2
  exit 1
fi

for source_file in \
  broker.py \
  start-worker.sh \
  padstack-pi-worker-broker.service \
  padstack-pi-worker@.service; do
  if [[ ! -f "${SOURCE_DIR}/${source_file}" ]]; then
    echo "missing source file: ${SOURCE_DIR}/${source_file}" >&2
    exit 1
  fi
done

command -v python3 >/dev/null 2>&1 || { echo "python3 is required" >&2; exit 1; }
command -v systemctl >/dev/null 2>&1 || { echo "systemctl is required" >&2; exit 1; }

install -d -m 0755 "${INSTALL_DIR}"
install -m 0644 "${SOURCE_DIR}/broker.py" "${INSTALL_DIR}/broker.py"
install -m 0755 "${SOURCE_DIR}/start-worker.sh" "${INSTALL_DIR}/start-worker.sh"
install -m 0644 "${SOURCE_DIR}/padstack-pi-worker-broker.service" \
  "${SYSTEMD_DIR}/padstack-pi-worker-broker.service"
install -m 0644 "${SOURCE_DIR}/padstack-pi-worker@.service" \
  "${SYSTEMD_DIR}/padstack-pi-worker@.service"
systemctl daemon-reload

cat <<'EOF'
Installed broker and worker units without starting them.
Create /opt/padstack/pi-worker/broker.env (mode 0600), then run:
  systemctl enable --now padstack-pi-worker-broker.service
EOF
