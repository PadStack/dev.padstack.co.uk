#!/usr/bin/env bash
# Install additive isolated-project units; preserve the legacy syson.service.
set -euo pipefail
SOURCE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
[[ ${EUID} -eq 0 ]] || { echo 'run inside LXC 101 as root' >&2; exit 1; }
install -d -m 0755 /opt/padstack/syson-broker
install -m 0644 "${SOURCE_DIR}/broker.py" /opt/padstack/syson-broker/broker.py
install -m 0644 "${SOURCE_DIR}/syson-broker.service" /etc/systemd/system/syson-broker.service
install -m 0644 "${SOURCE_DIR}/syson-project@.service" /etc/systemd/system/syson-project@.service
install -d -m 0700 /var/lib/syson/instances /var/lib/syson/broker
if [[ ! -s /opt/padstack/syson-broker/broker.env ]]; then
  echo 'missing /opt/padstack/syson-broker/broker.env with PADSTACK_AGENT_TOKEN' >&2
  exit 1
fi
chmod 600 /opt/padstack/syson-broker/broker.env
systemctl daemon-reload
systemctl enable --now syson-broker.service
ufw allow from 192.168.4.204 to any port 8195 proto tcp >/dev/null
ufw allow from 192.168.4.204 to any port 8100:8104 proto tcp >/dev/null
ufw --force enable >/dev/null
systemctl is-active --quiet syson-broker.service
