#!/usr/bin/env bash
# Manage the SysON LXC (VMID 101 on wyse2).
# Usage: syson-101.sh {setup|status|teardown|recreate} [--yes]

set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
. "${SCRIPT_DIR}/lib.sh"

usage() {
  cat <<'EOF'
Usage: syson-101.sh <command> [--yes]

Commands:
  setup      Create/start LXC 101, mount persistent data, deploy SysON and broker
  status     Show container/service/HTTP/broker status
  teardown   Destroy LXC 101 while preserving SysON data on wyse2
  recreate   Recreate LXC 101 while preserving SysON data

Options:
  --yes, -y  Do not prompt for destructive actions
EOF
}

ACTION="${1:-}"
[[ -n "${ACTION}" ]] || { usage; exit 1; }
shift || true
while [[ $# -gt 0 ]]; do
  if parse_common_flag "$1"; then
    shift
  else
    case "$1" in
      -h|--help) usage; exit 0 ;;
      *) die "unknown argument: $1" ;;
    esac
  fi
done

require_cmd ssh tar ping openssl
padstack_ssh_init

ensure_artifacts() {
  if [[ ! -f "${SYSON_REPO}/build/syson-application.jar" ]]; then
    [[ -f "${SYSON_REPO}/flake.nix" ]] || die "SysON repo not found at ${SYSON_REPO}"
    log "SysON JAR missing; building with Nix dev shell in ${SYSON_REPO}"
    (cd "${SYSON_REPO}" && nix develop -c ./scripts/build.sh)
  fi
  [[ -f "${SYSON_REPO}/build/syson-application.jar" ]] || die "SysON JAR not found after build"
}

ensure_syson_storage() {
  ssh_host "${SYSON_HOST}" "install -d -m 0755 /var/lib/padstack && install -d -m 0755 '${SYSON_HOST_DATA_DIR}'"
  local expected mount
  expected="${SYSON_HOST_DATA_DIR},mp=/var/lib/syson"
  mount="$(ssh_host "${SYSON_HOST}" "pct config ${SYSON_VMID} | sed -n 's/^mp0: //p'")"
  if [[ -z "${mount}" ]]; then
    log "Attaching persistent SysON data from ${SYSON_HOST}:${SYSON_HOST_DATA_DIR}"
    ssh_host "${SYSON_HOST}" "pct stop ${SYSON_VMID} >/dev/null 2>&1 || true"
    ssh_host "${SYSON_HOST}" "pct set ${SYSON_VMID} --mp0 '${expected}'"
    ssh_host "${SYSON_HOST}" "pct start ${SYSON_VMID}"
    wait_for_lxc "${SYSON_HOST}" "${SYSON_VMID}"
  elif [[ "${mount}" != "${expected}"* ]]; then
    die "unexpected mp0 on LXC ${SYSON_VMID}: ${mount}; expected ${expected}"
  fi
  ssh_host "${SYSON_HOST}" "pct exec ${SYSON_VMID} -- test -d /var/lib/syson" \
    || die "SysON persistent mount is not live"
}

ensure_syson_lxc() {
  if ! lxc_exists "${SYSON_HOST}" "${SYSON_VMID}"; then
    lxc_create "${SYSON_HOST}" "${SYSON_VMID}" "${SYSON_HOSTNAME}" "${SYSON_IP}" \
      "${SYSON_CORES}" "${SYSON_MEMORY}" "${SYSON_SWAP}" "${SYSON_DISK_GB}" 0
  else
    lxc_ensure_running "${SYSON_HOST}" "${SYSON_VMID}"
  fi
  ensure_syson_storage
}

sync_syson_broker_files() {
  padstack_ensure_control_secrets
  log "Syncing isolated project broker to LXC ${SYSON_VMID}"
  ssh_host "${SYSON_HOST}" "pct exec ${SYSON_VMID} -- install -d -m 0755 /root/padstack-syson-broker"
  tar -C "${PADSTACK_PROXMOX_DIR}/syson/broker" -cf - . \
    | ssh_host "${SYSON_HOST}" "pct exec ${SYSON_VMID} -- tar -xf - -C /root/padstack-syson-broker"
  local token
  token="$(sed -n 's/^AGENT_TOKEN=//p' "${PADSTACK_STATE_DIR}/control-104.secrets")"
  [[ -n "${token}" ]] || die "missing AGENT_TOKEN in control secrets"
  printf 'PADSTACK_AGENT_TOKEN=%s\n' "${token}" \
    | ssh_host "${SYSON_HOST}" "pct exec ${SYSON_VMID} -- bash -c 'install -d -m 0755 /opt/padstack/syson-broker; umask 077; cat > /opt/padstack/syson-broker/broker.env; chmod 600 /opt/padstack/syson-broker/broker.env; bash /root/padstack-syson-broker/install.sh; systemctl restart syson-broker.service'"
  unset token
}

sync_syson_files() {
  ensure_artifacts
  local files=(flake.nix flake.lock scripts/setup.sh scripts/deploy.sh systemd/syson.service systemd/syson-postgres.service build/syson-application.jar)
  if [[ -f "${SYSON_REPO}/build/syson-version.txt" ]]; then
    files+=(build/syson-version.txt)
  fi
  log "Syncing SysON deploy bundle to LXC ${SYSON_VMID}"
  ssh_host "${SYSON_HOST}" "pct exec ${SYSON_VMID} -- mkdir -p /root/SysON"
  tar -C "${SYSON_REPO}" -cf - "${files[@]}" \
    | ssh_host "${SYSON_HOST}" "pct exec ${SYSON_VMID} -- tar -xf - -C /root/SysON"
}

configure_firewall() {
  if ssh_host "${SYSON_HOST}" "pct exec ${SYSON_VMID} -- bash -c 'command -v ufw >/dev/null 2>&1'"; then
    log "Configuring ufw on LXC ${SYSON_VMID} (legacy SysON from LXC 100; project broker/runtimes from control ${CONTROL_IP})"
    pct_script "${SYSON_HOST}" "${SYSON_VMID}" "${NGINX_IP}" "${SYSON_PORT}" "${CONTROL_IP}" <<'EOF'
set -euo pipefail
ALLOW_IP="$1"; PORT="$2"; CONTROL_IP="$3"
ufw default deny incoming >/dev/null
ufw default allow outgoing >/dev/null
ufw allow from "${ALLOW_IP}" to any port "${PORT}" proto tcp >/dev/null
ufw allow from "${CONTROL_IP}" to any port 8195 proto tcp >/dev/null
ufw allow from "${CONTROL_IP}" to any port 8100:8104 proto tcp >/dev/null
ufw --force enable >/dev/null
EOF
  else
    warn "ufw is not installed in LXC ${SYSON_VMID}; port ${SYSON_PORT} is reachable on the LAN"
  fi
}

setup_syson() {
  ensure_syson_lxc
  ensure_nix_in_lxc "${SYSON_HOST}" "${SYSON_VMID}"
  sync_syson_files
  log "Provisioning SysON in LXC ${SYSON_VMID}"
  pct_script "${SYSON_HOST}" "${SYSON_VMID}" "${SYSON_IP}" "${SYSON_PORT}" <<'EOF'
set -euo pipefail
export PATH="/nix/var/nix/profiles/default/bin:$PATH"
SYSON_IP="$1"
SYSON_PORT="$2"

cd /root/SysON
# Keep legacy PostgreSQL credentials with the persistent cluster so recreation reconnects.
install -d -m 0755 /etc/syson
if [[ ! -f /etc/syson/syson.env && -f /var/lib/syson/syson.env ]]; then
  install -m 0600 /var/lib/syson/syson.env /etc/syson/syson.env
fi
bash scripts/setup.sh
install -m 0600 /etc/syson/syson.env /var/lib/syson/syson.env

if grep -q '^SERVER_ADDRESS=' /etc/syson/syson.env; then
  sed -i "s/^SERVER_ADDRESS=.*/SERVER_ADDRESS=${SYSON_IP}/" /etc/syson/syson.env
else
  printf 'SERVER_ADDRESS=%s\n' "${SYSON_IP}" >> /etc/syson/syson.env
fi
if grep -q '^SERVER_PORT=' /etc/syson/syson.env; then
  sed -i "s/^SERVER_PORT=.*/SERVER_PORT=${SYSON_PORT}/" /etc/syson/syson.env
else
  printf 'SERVER_PORT=%s\n' "${SYSON_PORT}" >> /etc/syson/syson.env
fi
chmod 600 /etc/syson/syson.env

install -d -m 0755 -o root -g root /opt/syson/app
install -o syson -g syson -m 0444 /root/SysON/build/syson-application.jar /opt/syson/app/syson-application.jar
if [[ -f /root/SysON/build/syson-version.txt ]]; then
  install -o root -g root -m 0444 /root/SysON/build/syson-version.txt /opt/syson/app/syson-version.txt
fi

systemctl daemon-reload
systemctl enable syson.service >/dev/null 2>&1 || true
systemctl restart syson.service

READY=0
for _ in $(seq 1 120); do
  if ! systemctl is-active --quiet syson.service; then
    echo "error: syson.service stopped during startup" >&2
    journalctl -u syson.service -n 100 --no-pager >&2 || true
    exit 1
  fi
  if curl -fsS --max-time 3 "http://${SYSON_IP}:${SYSON_PORT}/" 2>/dev/null | grep -q '<title>SysON</title>'; then
    READY=1
    break
  fi
  sleep 2
done
if [[ "${READY}" -ne 1 ]]; then
  echo "error: SysON did not become ready on ${SYSON_IP}:${SYSON_PORT}" >&2
  journalctl -u syson.service -n 120 --no-pager >&2 || true
  exit 1
fi
EOF
  sync_syson_broker_files
  configure_firewall
  log "SysON LXC ${SYSON_VMID} is ready at http://${SYSON_IP}:${SYSON_PORT}/ with persistent data and isolated project broker"
}

status_syson() {
  local st
  st="$(lxc_status "${SYSON_HOST}" "${SYSON_VMID}")"
  printf 'LXC %s on %s: %s\n' "${SYSON_VMID}" "${SYSON_HOST}" "${st}"
  if [[ "${st}" != "running" ]]; then
    return 1
  fi
  pct_script "${SYSON_HOST}" "${SYSON_VMID}" <<'EOF'
set -u
printf 'services: syson=%s syson-postgres=%s syson-broker=%s\n' \
  "$(systemctl is-active syson 2>/dev/null || true)" \
  "$(systemctl is-active syson-postgres 2>/dev/null || true)" \
  "$(systemctl is-active syson-broker 2>/dev/null || true)"
printf 'persistent mount: '; awk '$2 == "/var/lib/syson" {print $1 " -> " $2}' /proc/mounts
printf 'project runtimes: '; systemctl list-units 'syson-project@*.service' --state=running --no-legend 2>/dev/null | wc -l
EOF
  if pct_script "${SYSON_HOST}" "${SYSON_VMID}" "${SYSON_IP}" <<'EOF'
set -euo pipefail
curl -fsS --max-time 10 "http://$1:8195/health"
printf '\n'
EOF
  then
    :
  else
    printf 'SysON broker health check failed\n' >&2
    return 1
  fi
  if pct_script "${SYSON_HOST}" "${SYSON_VMID}" "${SYSON_IP}" "${SYSON_PORT}" <<'EOF'
set -euo pipefail
SYSON_IP="$1"; SYSON_PORT="$2"
body="$(curl -fsS --max-time 10 "http://${SYSON_IP}:${SYSON_PORT}/")"
grep -q '<title>SysON</title>' <<<"${body}"
echo "HTTP 200 http://${SYSON_IP}:${SYSON_PORT}/ (checked inside LXC)"
EOF
  then
    return 0
  fi
  printf 'HTTP check FAILED inside LXC for http://%s:%s/\n' "${SYSON_IP}" "${SYSON_PORT}" >&2
  return 1
}

teardown_syson() {
  confirm "Destroy LXC ${SYSON_VMID} (${SYSON_HOSTNAME}) on ${SYSON_HOST}? Persistent SysON data at ${SYSON_HOST}:${SYSON_HOST_DATA_DIR} is preserved." \
    || { warn "teardown cancelled"; return 0; }
  lxc_destroy "${SYSON_HOST}" "${SYSON_VMID}"
}

case "${ACTION}" in
  setup) setup_syson ;;
  status) status_syson ;;
  teardown) teardown_syson ;;
  recreate)
    confirm "Destroy and recreate LXC ${SYSON_VMID} (${SYSON_HOSTNAME}) on ${SYSON_HOST}? Persistent SysON data at ${SYSON_HOST}:${SYSON_HOST_DATA_DIR} is preserved." \
      || { warn "recreate cancelled"; exit 0; }
    lxc_destroy "${SYSON_HOST}" "${SYSON_VMID}"
    setup_syson
    ;;
  -h|--help|help) usage ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac
