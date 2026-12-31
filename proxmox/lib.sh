#!/usr/bin/env bash
# Shared helpers for PadStack Dev Proxmox container scripts.
# Intended to be sourced by the container scripts, which run from opencode and
# drive wyse1/wyse2/wyse3/emailserver over SSH.

set -euo pipefail

PADSTACK_PROXMOX_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PADSTACK_REPO_DIR="$(cd "${PADSTACK_PROXMOX_DIR}/.." && pwd)"
# shellcheck source=/dev/null
. "${PADSTACK_PROXMOX_DIR}/config.env"

ASSUME_YES="${ASSUME_YES:-0}"
PADSTACK_SSH_KEY=""

log() {
  printf '==> %s\n' "$*" >&2
}

warn() {
  printf 'warning: %s\n' "$*" >&2
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

require_cmd() {
  local cmd
  for cmd in "$@"; do
    command -v "$cmd" >/dev/null 2>&1 || die "required command not found on admin host: $cmd"
  done
}

confirm() {
  local prompt="$1"
  if [[ "${ASSUME_YES}" == "1" ]]; then
    return 0
  fi
  local answer
  read -r -p "${prompt} [y/N] " answer
  [[ "${answer}" =~ ^[Yy]$ ]]
}

_padstack_ssh_cleanup() {
  if [[ -n "${PADSTACK_SSH_KEY}" && -f "${PADSTACK_SSH_KEY}" ]]; then
    rm -f "${PADSTACK_SSH_KEY}"
  fi
}

padstack_ssh_init() {
  local src="${SSH_KEY_SOURCE:-}"
  if [[ -z "${src}" ]]; then
    local candidate
    for candidate in /root/.ssh/id_ed25519 /etc/ssh/wyse-keys/id_ed25519; do
      if [[ -r "${candidate}" ]]; then
        src="${candidate}"
        break
      fi
    done
  fi
  [[ -n "${src}" && -r "${src}" ]] || die "SSH private key not readable; set SSH_KEY_SOURCE"
  PADSTACK_SSH_KEY="$(mktemp "${TMPDIR:-/tmp}/padstack-proxmox-key.XXXXXX")"
  chmod 600 "${PADSTACK_SSH_KEY}"
  cat "${src}" > "${PADSTACK_SSH_KEY}"
  trap _padstack_ssh_cleanup EXIT
}

ssh_host() {
  local host="$1"
  shift
  [[ -n "${PADSTACK_SSH_KEY}" && -f "${PADSTACK_SSH_KEY}" ]] || die "padstack_ssh_init was not called"
  ssh -i "${PADSTACK_SSH_KEY}" \
    -o IdentitiesOnly=yes \
    -o BatchMode=yes \
    -o ConnectTimeout=15 \
    -o StrictHostKeyChecking=accept-new \
    "$host" "$@"
}

pct_script() {
  local host="$1" vmid="$2"
  shift 2
  ssh_host "${host}" "pct exec ${vmid} -- env PATH=/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin bash -s -- $*"
}

lxc_exists() {
  local host="$1" vmid="$2"
  ssh_host "${host}" "test -f /etc/pve/lxc/${vmid}.conf"
}

lxc_status() {
  local host="$1" vmid="$2"
  lxc_exists "${host}" "${vmid}" || { printf 'absent\n'; return 0; }
  ssh_host "${host}" "pct status ${vmid} 2>/dev/null | awk '{print \$2}'" || printf 'unknown\n'
}

wait_for_lxc() {
  local host="$1" vmid="$2"
  local i state
  for i in $(seq 1 90); do
    if ssh_host "${host}" "pct exec ${vmid} -- true" >/dev/null 2>&1; then
      state="$(ssh_host "${host}" "pct exec ${vmid} -- systemctl is-system-running 2>/dev/null || true")"
      case "${state}" in
        running|degraded|starting) return 0 ;;
      esac
    fi
    sleep 1
  done
  die "timed out waiting for LXC ${vmid} on ${host}"
}

ensure_template() {
  local host="$1"
  local tpath="${PVE_TEMPLATE_STORAGE}:vztmpl/${PROXMOX_TEMPLATE}"
  if ssh_host "${host}" "pveam list ${PVE_TEMPLATE_STORAGE} | grep -q '${PROXMOX_TEMPLATE}'"; then
    return 0
  fi
  log "Downloading LXC template ${PROXMOX_TEMPLATE} on ${host}"
  ssh_host "${host}" "pveam update >/dev/null && pveam download ${PVE_TEMPLATE_STORAGE} ${PROXMOX_TEMPLATE} >/dev/null"
  ssh_host "${host}" "pveam list ${PVE_TEMPLATE_STORAGE} | grep -q '${PROXMOX_TEMPLATE}'" \
    || die "template download failed on ${host}: ${tpath}"
}

check_ip_free() {
  local ip="$1"
  if ping -c 1 -W 1 "${ip}" >/dev/null 2>&1; then
    die "IP ${ip} already responds on the LAN; choose a free/reserved address"
  fi
}

lxc_create() {
  local host="$1" vmid="$2" hostname="$3" ip="$4" cores="$5" memory="$6" swap="$7" disk_gb="$8" with_tun="${9:-0}"
  lxc_exists "${host}" "${vmid}" && die "LXC ${vmid} already exists on ${host}"
  check_ip_free "${ip}"
  ensure_template "${host}"
  log "Creating LXC ${vmid} (${hostname}, ${ip}/${PVE_CIDR}) on ${host}"
  ssh_host "${host}" "pct create ${vmid} ${PVE_TEMPLATE_STORAGE}:vztmpl/${PROXMOX_TEMPLATE} \
    --hostname ${hostname} \
    --unprivileged 1 \
    --features nesting=1,keyctl=1 \
    --cores ${cores} \
    --memory ${memory} \
    --swap ${swap} \
    --rootfs ${PVE_STORAGE}:${disk_gb} \
    --net0 name=eth0,bridge=${PVE_BRIDGE},ip=${ip}/${PVE_CIDR},gw=${PVE_GATEWAY},type=veth \
    --onboot 1 \
    --ostype ubuntu \
    --arch amd64 \
    --timezone ${PVE_TIMEZONE} \
    --start 0"
  if [[ "${with_tun}" == "1" ]]; then
    printf '%s\n' \
      'lxc.cgroup2.devices.allow: c 10:200 rwm' \
      'lxc.mount.entry: /dev/net/tun dev/net/tun none bind,create=file' \
      | ssh_host "${host}" "cat >> /etc/pve/lxc/${vmid}.conf"
  fi
  ssh_host "${host}" "pct start ${vmid}"
  wait_for_lxc "${host}" "${vmid}"
}

lxc_ensure_running() {
  local host="$1" vmid="$2"
  lxc_exists "${host}" "${vmid}" || die "LXC ${vmid} does not exist on ${host}"
  local st
  st="$(lxc_status "${host}" "${vmid}")"
  if [[ "${st}" != "running" ]]; then
    log "Starting LXC ${vmid} on ${host}"
    ssh_host "${host}" "pct start ${vmid}"
  fi
  wait_for_lxc "${host}" "${vmid}"
}

lxc_destroy() {
  local host="$1" vmid="$2"
  if ! lxc_exists "${host}" "${vmid}"; then
    warn "LXC ${vmid} does not exist on ${host}; nothing to destroy"
    return 0
  fi
  log "Stopping and destroying LXC ${vmid} on ${host}"
  ssh_host "${host}" "pct stop ${vmid} >/dev/null 2>&1 || true"
  ssh_host "${host}" "pct destroy ${vmid} --force 1 --destroy-unreferenced-disks 1"
  local i
  for i in $(seq 1 30); do
    lxc_exists "${host}" "${vmid}" || return 0
    sleep 1
  done
  die "LXC ${vmid} still exists on ${host} after destroy"
}

# Create shared control-plane deployment secrets once, outside Git. These are
# consumed by LXC 104, SysON/PCBJam/Pi brokers, and service setup scripts.
padstack_ensure_control_secrets() {
  install -d -m 0700 "${PADSTACK_STATE_DIR}"
  local secrets="${PADSTACK_STATE_DIR}/control-104.secrets"
  if [[ ! -s "${secrets}" ]]; then
    command -v openssl >/dev/null 2>&1 || die "openssl is required to generate deployment secrets"
    (umask 077; {
      printf 'ADMIN_EMAIL=admin@padstack.co.uk\n'
      printf 'ADMIN_PASSWORD=%s\n' "$(openssl rand -hex 24)"
      printf 'OTP_SECRET=%s\n' "$(openssl rand -hex 32)"
      printf 'IDENTITY_SECRET=%s\n' "$(openssl rand -hex 32)"
      printf 'AGENT_TOKEN=%s\n' "$(openssl rand -hex 32)"
    } > "${secrets}")
  fi
  chmod 600 "${secrets}"
  grep -q '^ADMIN_PASSWORD=.\{20,\}' "${secrets}" || die "invalid admin bootstrap secret in ${secrets}"
  grep -q '^OTP_SECRET=.\{32,\}' "${secrets}" || die "invalid OTP secret in ${secrets}"
  grep -q '^IDENTITY_SECRET=.\{32,\}' "${secrets}" || die "invalid identity secret in ${secrets}"
  grep -q '^AGENT_TOKEN=.\{32,\}' "${secrets}" || die "invalid agent token in ${secrets}"
}

ensure_nix_in_lxc() {
  local host="$1" vmid="$2"
  if ssh_host "${host}" "pct exec ${vmid} -- test -x /nix/var/nix/profiles/default/bin/nix"; then
    return 0
  fi
  log "Installing Nix in LXC ${vmid} on ${host}"
  pct_script "${host}" "${vmid}" <<'EOF'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq curl xz-utils ca-certificates >/dev/null
curl -fsSL https://nixos.org/nix/install -o /tmp/nix-install.sh
sh /tmp/nix-install.sh --daemon --yes
rm -f /tmp/nix-install.sh
mkdir -p /etc/nix
if ! grep -q 'experimental-features' /etc/nix/nix.conf 2>/dev/null; then
  printf '\nexperimental-features = nix-command flakes\n' >> /etc/nix/nix.conf
fi
if [[ ! -e /etc/profile.d/nix.sh && -e /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh ]]; then
  ln -s /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh /etc/profile.d/nix.sh
fi
/nix/var/nix/profiles/default/bin/nix --version
EOF
  ssh_host "${host}" "pct exec ${vmid} -- test -x /nix/var/nix/profiles/default/bin/nix" \
    || die "Nix installation failed in LXC ${vmid} on ${host}"
}

# Simple --yes / --help argument helpers used by the per-container scripts.
parse_common_flag() {
  case "${1:-}" in
    --yes|-y) ASSUME_YES=1 ;;
    *) return 1 ;;
  esac
}
