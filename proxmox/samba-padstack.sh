#!/usr/bin/env bash
# Add and verify the dedicated PadStack share on the existing Samba LXC.
# This script never edits personal share definitions and has no teardown action.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
. "${SCRIPT_DIR}/lib.sh"

usage() {
  cat <<'EOF'
Usage: samba-padstack.sh {setup|status}

Creates only MediaPool/padstack-dev, its explicit Samba LXC bind mount, the
padstack-dev share, and root-only CIFS mounts on the Wyse Proxmox hosts.
No personal directory/share is changed and no project data is deleted.
EOF
}

ACTION="${1:-}"
[[ -n "${ACTION}" ]] || { usage; exit 1; }
case "${ACTION}" in
  setup|status) ;;
  -h|--help|help) usage; exit 0 ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac

require_cmd ssh openssl python3
padstack_ssh_init
CREDENTIAL_FILE="${PADSTACK_STATE_DIR}/samba-padstack-dev.credentials"

ensure_credentials() {
  install -d -m 0700 "${PADSTACK_STATE_DIR}"
  if [[ ! -s "${CREDENTIAL_FILE}" ]]; then
    local password
    password="$(openssl rand -hex 32)"
    (umask 077; printf 'username=%s\npassword=%s\ndomain=.\n' "${SAMBA_USER}" "${password}" > "${CREDENTIAL_FILE}")
    chmod 600 "${CREDENTIAL_FILE}"
    unset password
  fi
  chmod 600 "${CREDENTIAL_FILE}"
  grep -q "^username=${SAMBA_USER}$" "${CREDENTIAL_FILE}" || die "unexpected username in ${CREDENTIAL_FILE}"
}

ensure_dataset_and_mount() {
  if ! ssh_host "${SAMBA_ADMIN_HOST}" "zfs list -H -o name 'MediaPool/padstack-dev' >/dev/null 2>&1"; then
    if ssh_host "${SAMBA_ADMIN_HOST}" "test -e '${SAMBA_HOST_PATH}'"; then
      die "${SAMBA_HOST_PATH} exists but is not the expected ZFS dataset; refusing to reuse it"
    fi
    log "Creating dedicated ZFS dataset MediaPool/padstack-dev (no existing dataset is modified)"
    ssh_host "${SAMBA_ADMIN_HOST}" "zfs create 'MediaPool/padstack-dev'"
  fi
  ssh_host "${SAMBA_ADMIN_HOST}" "zfs set quota='${SAMBA_DATASET_QUOTA}' 'MediaPool/padstack-dev'"

  log "Ensuring the dedicated Samba service account in LXC ${SAMBA_VMID}"
  pct_script "${SAMBA_ADMIN_HOST}" "${SAMBA_VMID}" "${SAMBA_USER}" <<'EOF'
set -euo pipefail
USER_NAME="$1"
if ! getent group "${USER_NAME}" >/dev/null; then
  groupadd --system "${USER_NAME}"
fi
if ! id -u "${USER_NAME}" >/dev/null 2>&1; then
  useradd --system --gid "${USER_NAME}" --home-dir /nonexistent --shell /usr/sbin/nologin "${USER_NAME}"
fi
EOF

  local uid gid
  uid="$(ssh_host "${SAMBA_ADMIN_HOST}" "pct exec ${SAMBA_VMID} -- id -u ${SAMBA_USER}")"
  gid="$(ssh_host "${SAMBA_ADMIN_HOST}" "pct exec ${SAMBA_VMID} -- id -g ${SAMBA_USER}")"
  [[ "${uid}" =~ ^[0-9]+$ && "${gid}" =~ ^[0-9]+$ ]] || die "could not determine Samba service IDs"
  ssh_host "${SAMBA_ADMIN_HOST}" "install -d -m 0750 -o ${uid} -g ${gid} '${SAMBA_HOST_PATH}' '${SAMBA_HOST_PATH}/projects'"

  local existing mount_id
  existing="$(ssh_host "${SAMBA_ADMIN_HOST}" "pct config ${SAMBA_VMID} | grep '^mp[0-9]*: .*mp=${SAMBA_CONTAINER_PATH}\(,.*\)\?$' || true")"
  if [[ -z "${existing}" ]]; then
    mount_id="$(ssh_host "${SAMBA_ADMIN_HOST}" "for n in \$(seq 0 31); do pct config ${SAMBA_VMID} | grep -q \"^mp\${n}:\" || { printf '%s' \"\$n\"; break; }; done")"
    [[ "${mount_id}" =~ ^[0-9]+$ ]] || die "no free mpN entry on Samba LXC ${SAMBA_VMID}"
    log "Adding only ${SAMBA_HOST_PATH} as ${SAMBA_CONTAINER_PATH} in Samba LXC ${SAMBA_VMID}"
    ssh_host "${SAMBA_ADMIN_HOST}" "pct set ${SAMBA_VMID} --mp${mount_id} '${SAMBA_HOST_PATH},mp=${SAMBA_CONTAINER_PATH}'"
  elif ! grep -q "${SAMBA_HOST_PATH},mp=${SAMBA_CONTAINER_PATH}" <<<"${existing}"; then
    die "unexpected mount for ${SAMBA_CONTAINER_PATH}: ${existing}"
  fi
  ssh_host "${SAMBA_ADMIN_HOST}" "pct exec ${SAMBA_VMID} -- test -d '${SAMBA_CONTAINER_PATH}/projects'" \
    || die "PadStack bind mount is not live; config was added but Samba LXC ${SAMBA_VMID} requires a planned reload/restart"
}

configure_share() {
  log "Installing only the [${SAMBA_SHARE}] definition and reloading Samba"
  pct_script "${SAMBA_ADMIN_HOST}" "${SAMBA_VMID}" \
    "${SAMBA_SHARE}" "${SAMBA_CONTAINER_PATH}" "${SAMBA_USER}" <<'EOF'
set -euo pipefail
SHARE="$1"; SHARE_PATH="$2"; SERVICE_USER="$3"
CONF=/etc/samba/smb.conf
if ! grep -Fqx "[${SHARE}]" "${CONF}"; then
  stamp="$(date +%Y%m%d%H%M%S)"
  install -d -m 0700 /var/backups/padstack
  cp -a "${CONF}" "/var/backups/padstack/smb.conf.before-${SHARE}-${stamp}"
  cat >> "${CONF}" <<BLOCK

# PadStack Dev: managed separately from all personal shares.
[${SHARE}]
   path = ${SHARE_PATH}
   browseable = no
   guest ok = no
   read only = no
   valid users = ${SERVICE_USER}
   force user = ${SERVICE_USER}
   force group = ${SERVICE_USER}
   create mask = 0660
   directory mask = 0770
   inherit permissions = yes
   smb encrypt = required
   hosts allow = 192.168.4.0/22 100.64.0.0/10 127.0.0.1
BLOCK
fi
testparm -s >/dev/null
testparm -s --section-name "${SHARE}" | grep -Fqx "[${SHARE}]"
systemctl reload smbd
systemctl is-active --quiet smbd
EOF

  # Set or update only the dedicated service account's SMB password via stdin.
  local password
  password="$(sed -n 's/^password=//p' "${CREDENTIAL_FILE}")"
  [[ "${password}" =~ ^[0-9a-f]{64}$ ]] || die "unexpected credential format"
  if ssh_host "${SAMBA_ADMIN_HOST}" "pct exec ${SAMBA_VMID} -- pdbedit -L -u ${SAMBA_USER} >/dev/null 2>&1"; then
    printf '%s\n%s\n' "${password}" "${password}" \
      | ssh_host "${SAMBA_ADMIN_HOST}" "pct exec ${SAMBA_VMID} -- smbpasswd -s ${SAMBA_USER} >/dev/null"
  else
    printf '%s\n%s\n' "${password}" "${password}" \
      | ssh_host "${SAMBA_ADMIN_HOST}" "pct exec ${SAMBA_VMID} -- smbpasswd -s -a ${SAMBA_USER} >/dev/null"
  fi
  unset password
}

configure_wyse_mount() {
  local host="$1"
  log "Ensuring root-only encrypted CIFS mount on ${host}"
  if ! ssh_host "${host}" "command -v mount.cifs >/dev/null 2>&1"; then
    ssh_host "${host}" "export DEBIAN_FRONTEND=noninteractive; apt-get update -qq; apt-get install -y -qq cifs-utils >/dev/null"
  fi
  cat "${CREDENTIAL_FILE}" | ssh_host "${host}" "install -d -m 0700 /etc/padstack; umask 077; cat > /etc/padstack/smb.credentials; chmod 600 /etc/padstack/smb.credentials"
  ssh_host "${host}" "install -d -m 0700 /var/lib/padstack '${SAMBA_MOUNT_ROOT}'"

  local options="//${SAMBA_IP}/${SAMBA_SHARE} ${SAMBA_MOUNT_ROOT} cifs credentials=/etc/padstack/smb.credentials,vers=3.1.1,seal,noperm,cache=none,actimeo=1,nosuid,nodev,file_mode=0770,dir_mode=0770,uid=101000,gid=101000,_netdev,nofail 0 0"
  if ssh_host "${host}" "grep -q '[[:space:]]${SAMBA_MOUNT_ROOT}[[:space:]]' /etc/fstab"; then
    ssh_host "${host}" "grep -Fqx '${options}' /etc/fstab" \
      || die "an unrelated fstab entry already uses ${SAMBA_MOUNT_ROOT} on ${host}"
  else
    printf '%s\n' "${options}" | ssh_host "${host}" "cat >> /etc/fstab"
  fi
  if ! ssh_host "${host}" "findmnt -rn --mountpoint '${SAMBA_MOUNT_ROOT}' >/dev/null"; then
    ssh_host "${host}" "mount '${SAMBA_MOUNT_ROOT}'"
  fi
  ssh_host "${host}" "findmnt -rn --mountpoint '${SAMBA_MOUNT_ROOT}' -o SOURCE,FSTYPE,OPTIONS | grep -E '^//${SAMBA_IP}/${SAMBA_SHARE}[[:space:]]+cifs[[:space:]]' >/dev/null"

  # All test artifacts stay inside a uniquely created PadStack directory.
  local pct_test
  pct_test="$(ssh_host "${host}" "mktemp -d '${SAMBA_MOUNT_ROOT}/projects/.storage-test.XXXXXX'")"
  ssh_host "${host}" "set -e; printf ok > '${pct_test}/before'; mv '${pct_test}/before' '${pct_test}/after'; test \"\$(cat '${pct_test}/after')\" = ok; rm '${pct_test}/after'; rmdir '${pct_test}'"
}

status_storage() {
  printf 'Samba dataset/share and bind mount:\n'
  ssh_host "${SAMBA_ADMIN_HOST}" "zfs list -o name,used,avail,mountpoint 'MediaPool/padstack-dev'; pct config ${SAMBA_VMID} | grep -F '${SAMBA_HOST_PATH},mp=${SAMBA_CONTAINER_PATH}'; pct exec ${SAMBA_VMID} -- testparm -s --section-name ${SAMBA_SHARE}"
  local host
  for host in ${SAMBA_MOUNT_HOSTS}; do
    printf '%s: ' "${host}"
    ssh_host "${host}" "findmnt -rn --mountpoint '${SAMBA_MOUNT_ROOT}' -o SOURCE,FSTYPE,OPTIONS"
  done
}

case "${ACTION}" in
  setup)
    ensure_credentials
    ensure_dataset_and_mount
    configure_share
    for host in ${SAMBA_MOUNT_HOSTS}; do
      configure_wyse_mount "${host}"
    done
    log "Dedicated PadStack SMB storage is ready; personal shares were not modified"
    ;;
  status) status_storage ;;
esac
