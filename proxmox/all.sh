#!/usr/bin/env bash
# Orchestrate all PadStack Dev Proxmox containers.
# Usage: all.sh {setup|status|teardown|recreate} [--yes]

set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
. "${SCRIPT_DIR}/lib.sh"

usage() {
  cat <<'EOF'
Usage: all.sh <command> [--yes]

Commands:
  setup      Ensure Samba storage, control (104), SysON (101), PCBJam (102), Pi (103), nginx (100), emailserver
  status     Show storage, control, app, nginx, and emailserver status
  teardown   Destroy LXCs 104, 101, 102, 103, and 100; host/SMB data is preserved
  recreate   Recreate the containers while preserving host/SMB data, then deploy services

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

require_cmd ssh tar ping python3
padstack_ssh_init

run_status() {
  local rc=0
  echo "=== Shared project storage (Samba LXC ${SAMBA_VMID} / ${SAMBA_ADMIN_HOST}) ==="
  "${SCRIPT_DIR}/samba-padstack.sh" status >/dev/null 2>&1 || rc=1
  printf 'SMB mounts and share: OK\n'
  echo "=== Control plane (LXC ${CONTROL_VMID} / ${CONTROL_HOST}) ==="
  "${SCRIPT_DIR}/control-104.sh" status || rc=1
  echo "=== SysON (LXC ${SYSON_VMID} / ${SYSON_HOST}) ==="
  "${SCRIPT_DIR}/syson-101.sh" status || rc=1
  echo "=== PCBJam (LXC ${PCBJAM_VMID} / ${PCBJAM_HOST}) ==="
  "${SCRIPT_DIR}/pcbjam-102.sh" status || rc=1
  echo "=== Pi (LXC ${PI_VMID} / ${PI_HOST}) ==="
  "${SCRIPT_DIR}/pi-103.sh" status || rc=1
  echo "=== nginx (LXC ${NGINX_VMID} / ${NGINX_HOST}) ==="
  "${SCRIPT_DIR}/nginx-100.sh" status || rc=1
  echo "=== emailserver vhost ==="
  "${SCRIPT_DIR}/emailserver-vhost.sh" status || rc=1
  return "${rc}"
}

setup_all() {
  "${SCRIPT_DIR}/samba-padstack.sh" setup
  "${SCRIPT_DIR}/control-104.sh" setup
  "${SCRIPT_DIR}/syson-101.sh" setup
  "${SCRIPT_DIR}/pcbjam-102.sh" setup
  "${SCRIPT_DIR}/pi-103.sh" setup
  "${SCRIPT_DIR}/nginx-100.sh" setup
  "${SCRIPT_DIR}/emailserver-vhost.sh" deploy
}

case "${ACTION}" in
  setup) setup_all ;;
  status) run_status ;;
  teardown)
    confirm "Destroy LXCs ${CONTROL_VMID}, ${SYSON_VMID}, ${PCBJAM_VMID}, ${PI_VMID}, and ${NGINX_VMID}? SMB projects and persistent control/SysON/Pi host data are preserved." \
      || { warn "teardown cancelled"; exit 0; }
    "${SCRIPT_DIR}/control-104.sh" teardown --yes
    "${SCRIPT_DIR}/syson-101.sh" teardown --yes
    "${SCRIPT_DIR}/pcbjam-102.sh" teardown --yes
    "${SCRIPT_DIR}/pi-103.sh" teardown --yes
    "${SCRIPT_DIR}/nginx-100.sh" teardown --yes
    ;;
  recreate)
    confirm "Recreate LXCs ${CONTROL_VMID}, ${SYSON_VMID}, ${PCBJAM_VMID}, ${PI_VMID}, and ${NGINX_VMID}? SMB projects and persistent control/SysON/Pi host data are preserved." \
      || { warn "recreate cancelled"; exit 0; }
    "${SCRIPT_DIR}/samba-padstack.sh" setup
    "${SCRIPT_DIR}/control-104.sh" recreate --yes
    "${SCRIPT_DIR}/syson-101.sh" recreate --yes
    "${SCRIPT_DIR}/pcbjam-102.sh" recreate --yes
    "${SCRIPT_DIR}/pi-103.sh" recreate --yes
    "${SCRIPT_DIR}/nginx-100.sh" recreate --yes
    "${SCRIPT_DIR}/emailserver-vhost.sh" deploy
    ;;
  -h|--help|help) usage ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac
