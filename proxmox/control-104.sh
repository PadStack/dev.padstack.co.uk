#!/usr/bin/env bash
# Manage the PadStack identity/project control plane on wyse4.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
. "${SCRIPT_DIR}/lib.sh"

usage() {
  cat <<'EOF'
Usage: control-104.sh {base|setup|status|teardown|recreate} [--yes]

base      Create LXC 104 and its persistent/SMB mounts only.
setup     Build and deploy the control-plane service (includes base).
status    Check the container, mounts, service, and health endpoint.
teardown  Destroy LXC 104 but preserve control data and all SMB projects.
recreate  Recreate LXC 104 without deleting persistent control/project data.
EOF
}

ACTION="${1:-}"
[[ -n "${ACTION}" ]] || { usage; exit 1; }
shift || true
while [[ $# -gt 0 ]]; do
  if parse_common_flag "$1"; then shift; else
    case "$1" in -h|--help) usage; exit 0 ;; *) die "unknown argument: $1" ;; esac
  fi
done
require_cmd ssh tar curl openssl nix
padstack_ssh_init

ensure_mounts() {
  local mp0 mp1
  mp0="$(ssh_host "${CONTROL_HOST}" "pct config ${CONTROL_VMID} | sed -n 's/^mp0: //p'")"
  mp1="$(ssh_host "${CONTROL_HOST}" "pct config ${CONTROL_VMID} | sed -n 's/^mp1: //p'")"
  local expected0="${CONTROL_HOST_DATA_DIR},mp=/var/lib/padstack/state"
  local expected1="${SAMBA_MOUNT_ROOT}/projects,mp=/var/lib/padstack/projects"
  if [[ -n "${mp0}" && "${mp0}" != "${expected0}"* ]]; then die "unexpected mp0 on LXC ${CONTROL_VMID}: ${mp0}"; fi
  if [[ -n "${mp1}" && "${mp1}" != "${expected1}"* ]]; then die "unexpected mp1 on LXC ${CONTROL_VMID}: ${mp1}"; fi
  if [[ -z "${mp0}" || -z "${mp1}" ]]; then
    ssh_host "${CONTROL_HOST}" "pct stop ${CONTROL_VMID} >/dev/null 2>&1 || true"
    [[ -n "${mp0}" ]] || ssh_host "${CONTROL_HOST}" "pct set ${CONTROL_VMID} --mp0 '${expected0}'"
    [[ -n "${mp1}" ]] || ssh_host "${CONTROL_HOST}" "pct set ${CONTROL_VMID} --mp1 '${expected1}'"
    ssh_host "${CONTROL_HOST}" "pct start ${CONTROL_VMID}"
    wait_for_lxc "${CONTROL_HOST}" "${CONTROL_VMID}"
  fi
}

base_control() {
  ssh_host "${CONTROL_HOST}" "install -d -m 0700 -o 101000 -g 101000 '${CONTROL_HOST_DATA_DIR}'"
  if ! lxc_exists "${CONTROL_HOST}" "${CONTROL_VMID}"; then
    lxc_create "${CONTROL_HOST}" "${CONTROL_VMID}" "${CONTROL_HOSTNAME}" "${CONTROL_IP}" \
      "${CONTROL_CORES}" "${CONTROL_MEMORY}" "${CONTROL_SWAP}" "${CONTROL_DISK_GB}" 0
  else
    lxc_ensure_running "${CONTROL_HOST}" "${CONTROL_VMID}"
  fi
  ensure_mounts
  pct_script "${CONTROL_HOST}" "${CONTROL_VMID}" <<'EOF'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq ca-certificates curl ufw python3 >/dev/null
if ! id -u control >/dev/null 2>&1; then
  if getent passwd 1000 >/dev/null || getent group 1000 >/dev/null; then
    echo 'UID/GID 1000 is already used by a non-control account' >&2
    exit 1
  fi
  groupadd --gid 1000 control
  useradd --uid 1000 --gid 1000 --home-dir /var/lib/padstack/state --shell /usr/sbin/nologin control
fi
[[ "$(id -u control)" == 1000 && "$(id -g control)" == 1000 ]]
install -d -m 0700 -o control -g control /var/lib/padstack/state /var/lib/padstack/state/mail
EOF
}

ensure_local_secrets() {
  install -d -m 0700 "${PADSTACK_STATE_DIR}"
  local secrets="${PADSTACK_STATE_DIR}/control-104.secrets"
  if [[ ! -s "${secrets}" ]]; then
    (umask 077; {
      printf 'ADMIN_EMAIL=admin@padstack.co.uk\n'
      printf 'ADMIN_PASSWORD=%s\n' "$(openssl rand -hex 24)"
      printf 'OTP_SECRET=%s\n' "$(openssl rand -hex 32)"
      printf 'IDENTITY_SECRET=%s\n' "$(openssl rand -hex 32)"
      printf 'AGENT_TOKEN=%s\n' "$(openssl rand -hex 32)"
    } > "${secrets}")
  fi
  chmod 600 "${secrets}"
  grep -q '^ADMIN_PASSWORD=.\{20,\}' "${secrets}" || die "invalid admin bootstrap secret"
  grep -q '^OTP_SECRET=.\{32,\}' "${secrets}" || die "invalid OTP secret"
  grep -q '^IDENTITY_SECRET=.\{32,\}' "${secrets}" || die "invalid identity secret"
  grep -q '^AGENT_TOKEN=.\{32,\}' "${secrets}" || die "invalid agent token"
}

sync_control() {
  log "Building and deploying the static control-plane binary"
  (cd "${PADSTACK_REPO_DIR}/control" && \
    nix shell nixpkgs#go -c bash -c 'CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o padstack-control ./cmd/padstack-control')
  tar -C "${PADSTACK_REPO_DIR}/control" -cf - padstack-control \
    | ssh_host "${CONTROL_HOST}" "pct exec ${CONTROL_VMID} -- bash -c 'install -d -m 0755 /opt/padstack/control; tar -xf - -C /opt/padstack/control; chmod 755 /opt/padstack/control/padstack-control'"
  tar -C "${SCRIPT_DIR}/control" -cf - padstack-control.service \
    | ssh_host "${CONTROL_HOST}" "pct exec ${CONTROL_VMID} -- tar -xf - -C /etc/systemd/system"

  local secrets smtp_secrets env_tmp
  secrets="${PADSTACK_STATE_DIR}/control-104.secrets"
  smtp_secrets="${PADSTACK_STATE_DIR}/miab-admin-padstack.credentials"
  [[ -s "${smtp_secrets}" ]] || die "MIAB service credentials are missing at ${smtp_secrets}"
  env_tmp="$(mktemp "${TMPDIR:-/tmp}/padstack-control-env.XXXXXX")"
  chmod 600 "${env_tmp}"
  local admin_password otp_secret identity_secret agent_token smtp_password
  admin_password="$(sed -n 's/^ADMIN_PASSWORD=//p' "${secrets}")"
  otp_secret="$(sed -n 's/^OTP_SECRET=//p' "${secrets}")"
  identity_secret="$(sed -n 's/^IDENTITY_SECRET=//p' "${secrets}")"
  agent_token="$(sed -n 's/^AGENT_TOKEN=//p' "${secrets}")"
  smtp_password="$(sed -n 's/^password=//p' "${smtp_secrets}")"
  cat > "${env_tmp}" <<EOF
PADSTACK_DB=/var/lib/padstack/state/control.db
PADSTACK_PROJECT_ROOT=/var/lib/padstack/projects
PADSTACK_LISTEN_ADDR=${CONTROL_IP}:${CONTROL_PORT}
PADSTACK_ADMIN_EMAIL=admin@padstack.co.uk
PADSTACK_ADMIN_PASSWORD=${admin_password}
PADSTACK_SEED_DOMAINS=padstack.co.uk,thebellchambers.co.uk
PADSTACK_ORIGINS=https://dev.padstack.co.uk
PADSTACK_TRUST_PROXY=true
PADSTACK_COOKIE_SECURE=true
PADSTACK_OTP_SECRET=${otp_secret}
PADSTACK_IDENTITY_SECRET=${identity_secret}
PADSTACK_AGENT_TOKEN=${agent_token}
PADSTACK_MAIL_MODE=smtp
PADSTACK_SMTP_ADDR=box.thebellchambers.uk:587
PADSTACK_SMTP_HOST=box.thebellchambers.uk
PADSTACK_SMTP_USERNAME=padstack-dev@padstack.co.uk
PADSTACK_SMTP_PASSWORD=${smtp_password}
PADSTACK_MAIL_FROM=admin@padstack.co.uk
EOF
  cat "${env_tmp}" | ssh_host "${CONTROL_HOST}" "pct exec ${CONTROL_VMID} -- bash -c 'install -d -m 0700 /etc/padstack; umask 077; cat > /etc/padstack/control.env; chmod 600 /etc/padstack/control.env'"
  rm -f "${env_tmp}"
  unset admin_password otp_secret identity_secret agent_token smtp_password

  pct_script "${CONTROL_HOST}" "${CONTROL_VMID}" "${CONTROL_PORT}" <<'EOF'
set -euo pipefail
PORT="$1"
systemctl daemon-reload
systemctl enable padstack-control.service >/dev/null
systemctl restart padstack-control.service
ufw default deny incoming >/dev/null
ufw default allow outgoing >/dev/null
for ip in 192.168.4.200 192.168.4.201 192.168.4.202 192.168.4.203 192.168.4.204; do
  ufw allow from "${ip}" to any port "${PORT}" proto tcp >/dev/null
done
ufw --force enable >/dev/null
EOF

  local ready=0
  for _ in $(seq 1 45); do
    if ssh_host "${CONTROL_HOST}" "pct exec ${CONTROL_VMID} -- curl -fsS --max-time 2 http://${CONTROL_IP}:${CONTROL_PORT}/healthz" >/dev/null 2>&1; then
      ready=1
      break
    fi
    sleep 1
  done
  [[ "${ready}" == 1 ]] || die "control plane did not become healthy"

  log "Installing two-way SysML synchronization service"
  tar -C "${SCRIPT_DIR}/syson/sync" -cf - . \
    | ssh_host "${CONTROL_HOST}" "pct exec ${CONTROL_VMID} -- bash -c 'install -d -m 0755 /root/padstack-syson-sync; tar -xf - -C /root/padstack-syson-sync; bash /root/padstack-syson-sync/install.sh; systemctl restart syson-sync.service'"
  pct_script "${CONTROL_HOST}" "${CONTROL_VMID}" <<'EOF'
set -euo pipefail
systemctl is-active --quiet padstack-control.service syson-sync.service
EOF
}

status_control() {
  local st
  st="$(lxc_status "${CONTROL_HOST}" "${CONTROL_VMID}")"
  printf 'LXC %s on %s: %s\n' "${CONTROL_VMID}" "${CONTROL_HOST}" "${st}"
  [[ "${st}" == running ]] || return 1
  pct_script "${CONTROL_HOST}" "${CONTROL_VMID}" "${CONTROL_IP}" "${CONTROL_PORT}" <<'EOF'
set -u
printf 'services: padstack-control=%s syson-sync=%s\n' \
  "$(systemctl is-active padstack-control 2>/dev/null || true)" \
  "$(systemctl is-active syson-sync 2>/dev/null || true)"
printf 'state mount: '; awk '$2 == "/var/lib/padstack/state" {print $1 " -> " $2}' /proc/mounts
printf 'project mount: '; awk '$2 == "/var/lib/padstack/projects" {print $1 " -> " $2}' /proc/mounts
if curl -fsS --max-time 5 "http://$1:$2/healthz"; then printf '\n'; else exit 1; fi
EOF
}

case "${ACTION}" in
  base) base_control ;;
  setup)
    [[ -f "${PADSTACK_REPO_DIR}/control/go.mod" ]] || die "control source is not available"
    base_control
    ensure_local_secrets
    sync_control
    status_control
    ;;
  status) status_control ;;
  teardown)
    confirm "Destroy LXC ${CONTROL_VMID} on ${CONTROL_HOST} while preserving control data and SMB projects?" || { warn "teardown cancelled"; exit 0; }
    lxc_destroy "${CONTROL_HOST}" "${CONTROL_VMID}"
    ;;
  recreate)
    confirm "Recreate LXC ${CONTROL_VMID} while preserving control data and SMB projects?" || { warn "recreate cancelled"; exit 0; }
    lxc_destroy "${CONTROL_HOST}" "${CONTROL_VMID}"
    base_control
    ensure_local_secrets
    sync_control
    ;;
  -h|--help|help) usage ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac
