#!/usr/bin/env bash
# Manage the PCBJam LXC (VMID 102 on wyse1).
# Usage: pcbjam-102.sh {setup|status|teardown|recreate} [--yes]

set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
. "${SCRIPT_DIR}/lib.sh"

usage() {
  cat <<'EOF'
Usage: pcbjam-102.sh <command> [--yes]

Commands:
  setup      Create/start LXC 102, mount SMB projects, deploy PCBJam + backend
  status     Show container/service/HTTP/mount status
  teardown   Destroy LXC 102 (project files on SMB are preserved)
  recreate   Recreate LXC 102 while preserving SMB project files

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

ensure_pcbjam_storage() {
  ssh_host "${PCBJAM_HOST}" "test -d '${SAMBA_MOUNT_ROOT}/projects'" \
    || die "PadStack SMB project mount is missing on ${PCBJAM_HOST}; run ./samba-padstack.sh setup first"
  local expected mount
  expected="${SAMBA_MOUNT_ROOT}/projects,mp=/var/lib/pcbjam/projects"
  mount="$(ssh_host "${PCBJAM_HOST}" "pct config ${PCBJAM_VMID} | sed -n 's/^mp0: //p'")"
  if [[ -z "${mount}" ]]; then
    log "Attaching canonical project storage to LXC ${PCBJAM_VMID}"
    ssh_host "${PCBJAM_HOST}" "pct stop ${PCBJAM_VMID} >/dev/null 2>&1 || true"
    ssh_host "${PCBJAM_HOST}" "pct set ${PCBJAM_VMID} --mp0 '${expected}'"
    ssh_host "${PCBJAM_HOST}" "pct start ${PCBJAM_VMID}"
    wait_for_lxc "${PCBJAM_HOST}" "${PCBJAM_VMID}"
  elif [[ "${mount}" != "${expected}"* ]]; then
    die "unexpected mp0 on LXC ${PCBJAM_VMID}: ${mount}; expected ${expected}"
  fi
  ssh_host "${PCBJAM_HOST}" "pct exec ${PCBJAM_VMID} -- test -d /var/lib/pcbjam/projects" \
    || die "PCBJam project mount is not live"
}

ensure_pcbjam_lxc() {
  if ! lxc_exists "${PCBJAM_HOST}" "${PCBJAM_VMID}"; then
    lxc_create "${PCBJAM_HOST}" "${PCBJAM_VMID}" "${PCBJAM_HOSTNAME}" "${PCBJAM_IP}" \
      "${PCBJAM_CORES}" "${PCBJAM_MEMORY}" "${PCBJAM_SWAP}" "${PCBJAM_DISK_GB}" 0
  else
    lxc_ensure_running "${PCBJAM_HOST}" "${PCBJAM_VMID}"
  fi
  ensure_pcbjam_storage
}

sync_pcbjam_identity_secret() {
  padstack_ensure_control_secrets
  local secret
  secret="$(sed -n 's/^IDENTITY_SECRET=//p' "${PADSTACK_STATE_DIR}/control-104.secrets")"
  [[ -n "${secret}" ]] || die "missing IDENTITY_SECRET in control secrets"
  printf 'PADSTACK_IDENTITY_SECRET=%s\n' "${secret}" \
    | ssh_host "${PCBJAM_HOST}" "pct exec ${PCBJAM_VMID} -- bash -c 'install -d -m 0755 /var/lib/pcbjam; umask 077; cat > /var/lib/pcbjam/padstack-backend.env; chmod 600 /var/lib/pcbjam/padstack-backend.env; chown root:root /var/lib/pcbjam/padstack-backend.env'"
  unset secret
}

sync_pcbjam_source() {
  [[ -d "${PCBJAM_REPO}" ]] || die "PCBJam source repo not found at ${PCBJAM_REPO}"
  log "Syncing PCBJam source to LXC ${PCBJAM_VMID}"
  ssh_host "${PCBJAM_HOST}" "pct exec ${PCBJAM_VMID} -- mkdir -p /root/PCBJam"
  tar -C "${PCBJAM_REPO}" \
    --exclude='./.git' \
    --exclude='./var' \
    --exclude='./logs' \
    --exclude='./web/node_modules' \
    --exclude='./web/standalone/dist' \
    --exclude='./web/standalone/public/plugin-runtime' \
    -cf - . \
    | ssh_host "${PCBJAM_HOST}" "pct exec ${PCBJAM_VMID} -- tar -xf - -C /root/PCBJam"
  # Keep the loopback listener for installer/local health checks and add the
  # fixed LAN address LXC 100 proxies to.
  pct_script "${PCBJAM_HOST}" "${PCBJAM_VMID}" "${PCBJAM_IP}" <<'EOF'
set -euo pipefail
PCBJAM_IP="$1"
sed -i -E "s/^([[:space:]]*)bind 127\\.0\\.0\\.1([[:space:]]*)$/\\1bind 127.0.0.1 ${PCBJAM_IP}\\2/" /root/PCBJam/deploy/selfhost/Caddyfile
grep -q "bind 127.0.0.1 ${PCBJAM_IP}" /root/PCBJam/deploy/selfhost/Caddyfile
EOF
}

configure_firewall() {
  if ssh_host "${PCBJAM_HOST}" "pct exec ${PCBJAM_VMID} -- bash -c 'command -v ufw >/dev/null 2>&1'"; then
    log "Configuring ufw on LXC ${PCBJAM_VMID} (allow ${PCBJAM_PORT}/tcp from LXC 100 and control ${CONTROL_IP})"
    pct_script "${PCBJAM_HOST}" "${PCBJAM_VMID}" "${NGINX_IP}" "${PCBJAM_PORT}" "${CONTROL_IP}" <<'EOF'
set -euo pipefail
ALLOW_IP="$1"; PORT="$2"; CONTROL_IP="$3"
ufw default deny incoming >/dev/null
ufw default allow outgoing >/dev/null
ufw allow from "${ALLOW_IP}" to any port "${PORT}" proto tcp >/dev/null
ufw allow from "${CONTROL_IP}" to any port "${PORT}" proto tcp >/dev/null
ufw --force enable >/dev/null
EOF
  else
    warn "ufw is not installed in LXC ${PCBJAM_VMID}; port ${PCBJAM_PORT} is reachable on the LAN"
  fi
}

setup_pcbjam() {
  ensure_pcbjam_lxc
  ensure_nix_in_lxc "${PCBJAM_HOST}" "${PCBJAM_VMID}"
  sync_pcbjam_source
  sync_pcbjam_identity_secret
  log "Building and deploying PCBJam in LXC ${PCBJAM_VMID} with Nix"
  pct_script "${PCBJAM_HOST}" "${PCBJAM_VMID}" "${PCBJAM_IP}" "${PCBJAM_PORT}" <<'EOF'
set -euo pipefail
export PATH="/nix/var/nix/profiles/default/bin:$PATH"
PCBJAM_IP="$1"
PCBJAM_PORT="$2"

cd /root/PCBJam
export PCBJAM_TAG="${PCBJAM_TAG:-v0.4.5}"
export PCBJAM_LIB_TAG="${PCBJAM_LIB_TAG:-10.0.5}"
export PCBJAM_BASE_PATH="/pcbjam"
export PCBJAM_PUBLIC_URL="https://dev.padstack.co.uk/pcbjam/"

nix develop -c ./deploy/selfhost/install.sh

READY=0
for _ in $(seq 1 60); do
  if systemctl is-active --quiet pcbjam.service && curl -fsS --max-time 3 "http://127.0.0.1:${PCBJAM_PORT}/" >/dev/null 2>&1; then
    READY=1
    break
  fi
  sleep 1
done
if [[ "${READY}" -ne 1 ]]; then
  echo "error: PCBJam Caddy did not become ready on 127.0.0.1:${PCBJAM_PORT}" >&2
  systemctl status pcbjam.service --no-pager >&2 || true
  journalctl -u pcbjam.service -n 100 --no-pager >&2 || true
  exit 1
fi

# Verify the LAN listener as well (local LXC address).
curl -fsS --max-time 5 "http://${PCBJAM_IP}:${PCBJAM_PORT}/" | grep -q '<title>PCBJam'
EOF
  configure_firewall
  log "PCBJam LXC ${PCBJAM_VMID} is ready at http://${PCBJAM_IP}:${PCBJAM_PORT}/"
}

status_pcbjam() {
  local st
  st="$(lxc_status "${PCBJAM_HOST}" "${PCBJAM_VMID}")"
  printf 'LXC %s on %s: %s\n' "${PCBJAM_VMID}" "${PCBJAM_HOST}" "${st}"
  if [[ "${st}" != "running" ]]; then
    return 1
  fi
  pct_script "${PCBJAM_HOST}" "${PCBJAM_VMID}" "${PCBJAM_IP}" "${PCBJAM_PORT}" <<'EOF'
set -u
PCBJAM_IP="$1"; PCBJAM_PORT="$2"
printf 'services: pcbjam=%s pcbjam-backend=%s\n' \
  "$(systemctl is-active pcbjam 2>/dev/null || true)" \
  "$(systemctl is-active pcbjam-backend 2>/dev/null || true)"
printf 'project mount: '; awk '$2 == "/var/lib/pcbjam/projects" {print $1 " -> " $2}' /proc/mounts
systemctl is-active --quiet pcbjam-backend
body="$(curl -fsS --max-time 10 "http://127.0.0.1:${PCBJAM_PORT}/" 2>/dev/null || true)"
if grep -q '<title>PCBJam' <<<"${body}"; then
  printf 'HTTP 200 http://%s:%s/ (checked inside LXC)\n' "${PCBJAM_IP}" "${PCBJAM_PORT}"
  exit 0
fi
printf 'HTTP check FAILED inside LXC for http://%s:%s/\n' "${PCBJAM_IP}" "${PCBJAM_PORT}" >&2
exit 1
EOF
}

teardown_pcbjam() {
  confirm "Destroy LXC ${PCBJAM_VMID} (${PCBJAM_HOSTNAME}) on ${PCBJAM_HOST}? Project files on SMB are preserved." \
    || { warn "teardown cancelled"; return 0; }
  lxc_destroy "${PCBJAM_HOST}" "${PCBJAM_VMID}"
}

case "${ACTION}" in
  setup) setup_pcbjam ;;
  status) status_pcbjam ;;
  teardown) teardown_pcbjam ;;
  recreate)
    confirm "Destroy and recreate LXC ${PCBJAM_VMID} (${PCBJAM_HOSTNAME}) on ${PCBJAM_HOST}? SMB project files are preserved; local user libraries are recreated." \
      || { warn "recreate cancelled"; exit 0; }
    lxc_destroy "${PCBJAM_HOST}" "${PCBJAM_VMID}"
    setup_pcbjam
    ;;
  -h|--help|help) usage ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac
