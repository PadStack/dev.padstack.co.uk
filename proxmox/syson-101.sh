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
  setup      Create/start LXC 101 and deploy the SysON runtime, database and JAR
  status     Show container/service/HTTP status
  teardown   Stop and destroy LXC 101 (destroys its database)
  recreate   Destroy LXC 101, then run setup from scratch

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

require_cmd ssh tar ping
padstack_ssh_init

ensure_artifacts() {
  if [[ ! -f "${SYSON_REPO}/build/syson-application.jar" ]]; then
    [[ -f "${SYSON_REPO}/flake.nix" ]] || die "SysON repo not found at ${SYSON_REPO}"
    log "SysON JAR missing; building with Nix dev shell in ${SYSON_REPO}"
    (cd "${SYSON_REPO}" && nix develop -c ./scripts/build.sh)
  fi
  [[ -f "${SYSON_REPO}/build/syson-application.jar" ]] || die "SysON JAR not found after build"
}

ensure_syson_lxc() {
  if ! lxc_exists "${SYSON_HOST}" "${SYSON_VMID}"; then
    lxc_create "${SYSON_HOST}" "${SYSON_VMID}" "${SYSON_HOSTNAME}" "${SYSON_IP}" \
      "${SYSON_CORES}" "${SYSON_MEMORY}" "${SYSON_SWAP}" "${SYSON_DISK_GB}" 0
  else
    lxc_ensure_running "${SYSON_HOST}" "${SYSON_VMID}"
  fi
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
    log "Configuring ufw on LXC ${SYSON_VMID} (allow ${SYSON_PORT}/tcp only from LXC 100 ${NGINX_IP})"
    pct_script "${SYSON_HOST}" "${SYSON_VMID}" "${NGINX_IP}" "${SYSON_PORT}" <<'EOF'
set -euo pipefail
ALLOW_IP="$1"; PORT="$2"
ufw default deny incoming >/dev/null
ufw default allow outgoing >/dev/null
ufw allow from "${ALLOW_IP}" to any port "${PORT}" proto tcp >/dev/null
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
bash scripts/setup.sh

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
  configure_firewall
  log "SysON LXC ${SYSON_VMID} is ready at http://${SYSON_IP}:${SYSON_PORT}/"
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
printf 'services: syson=%s syson-postgres=%s\n' \
  "$(systemctl is-active syson 2>/dev/null || true)" \
  "$(systemctl is-active syson-postgres 2>/dev/null || true)"
EOF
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
  confirm "Destroy LXC ${SYSON_VMID} (${SYSON_HOSTNAME}) on ${SYSON_HOST} and its SysON database?" \
    || { warn "teardown cancelled"; return 0; }
  lxc_destroy "${SYSON_HOST}" "${SYSON_VMID}"
}

case "${ACTION}" in
  setup) setup_syson ;;
  status) status_syson ;;
  teardown) teardown_syson ;;
  recreate)
    confirm "Destroy and recreate LXC ${SYSON_VMID} (${SYSON_HOSTNAME}) on ${SYSON_HOST}? Data in the LXC will be lost." \
      || { warn "recreate cancelled"; exit 0; }
    lxc_destroy "${SYSON_HOST}" "${SYSON_VMID}"
    setup_syson
    ;;
  -h|--help|help) usage ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac
