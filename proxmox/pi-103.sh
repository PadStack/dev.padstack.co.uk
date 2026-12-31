#!/usr/bin/env bash
# Manage the Pi coding agent LXC (VMID 103 on wyse3).
# Usage: pi-103.sh {setup|status|set-key|teardown|recreate} [--yes]

set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
. "${SCRIPT_DIR}/lib.sh"

usage() {
  cat <<'EOF'
Usage: pi-103.sh <command> [--yes]

Commands:
  setup      Create/start LXC 103 and deploy legacy Pi Web plus isolated worker brokers
  status     Show container/services/mounts/model-key/HTTP status
  set-key    Prompt for the OpenCode Go key, store it outside Git, and restart Pi services
  teardown   Destroy LXC 103 but preserve legacy and multi-user worker data on wyse3
  recreate   Recreate the runtime while preserving both persistent data trees

Options:
  --yes, -y  Do not prompt for destructive actions

Environment:
  OPENCODE_API_KEY  Optional key for non-interactive setup; saved in PADSTACK_STATE_DIR
  PI_DEFAULT_MODEL  Initial OpenCode Go model (default: kimi-k3.1-pro)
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

require_cmd ssh tar ping python3 openssl
padstack_ssh_init

PI_API_KEY_FILE="${PADSTACK_STATE_DIR}/pi-103-opencode-api-key"

ensure_local_state() {
  install -d -m 0700 "${PADSTACK_STATE_DIR}"
}

validate_api_key() {
  [[ "${1:-}" =~ ^[A-Za-z0-9._-]{20,}$ ]]
}

store_api_key() {
  local key="$1"
  validate_api_key "${key}" || die "invalid OpenCode API key format"
  ensure_local_state
  (umask 077; printf '%s\n' "${key}" > "${PI_API_KEY_FILE}")
  chmod 600 "${PI_API_KEY_FILE}"
}

ensure_pi_lxc() {
  ssh_host "${PI_HOST}" "install -d -m 0700 -o 100000 -g 100000 '${PI_HOST_DATA_DIR}'"
  ssh_host "${PI_HOST}" "test -d '${SAMBA_MOUNT_ROOT}/projects'" \
    || die "PadStack SMB project mount is missing on ${PI_HOST}; run ./samba-padstack.sh setup first"
  ssh_host "${PI_HOST}" "install -d -m 0711 -o 100000 -g 100000 '${PI_WORKER_HOST_DATA_DIR}'"
  if ! lxc_exists "${PI_HOST}" "${PI_VMID}"; then
    lxc_create "${PI_HOST}" "${PI_VMID}" "${PI_HOSTNAME}" "${PI_IP}" \
      "${PI_CORES}" "${PI_MEMORY}" "${PI_SWAP}" "${PI_DISK_GB}" 0
  else
    lxc_ensure_running "${PI_HOST}" "${PI_VMID}"
  fi

  local mount expected
  expected="${PI_HOST_DATA_DIR},mp=/var/lib/pi"
  mount="$(ssh_host "${PI_HOST}" "pct config ${PI_VMID} | sed -n 's/^mp0: //p'")"
  if [[ -z "${mount}" ]]; then
    log "Mounting persistent Pi sessions/workspaces from ${PI_HOST}:${PI_HOST_DATA_DIR}"
    ssh_host "${PI_HOST}" "pct stop ${PI_VMID} >/dev/null 2>&1 || true"
    ssh_host "${PI_HOST}" "pct set ${PI_VMID} --mp0 '${expected}'"
    ssh_host "${PI_HOST}" "pct start ${PI_VMID}"
    wait_for_lxc "${PI_HOST}" "${PI_VMID}"
  elif [[ "${mount}" != "${expected}"* ]]; then
    die "unexpected mp0 on LXC ${PI_VMID}: ${mount}; expected ${expected}"
  fi

  expected="${PI_WORKER_HOST_DATA_DIR},mp=/var/lib/pi-workers"
  mount="$(ssh_host "${PI_HOST}" "pct config ${PI_VMID} | sed -n 's/^mp1: //p'")"
  if [[ -z "${mount}" ]]; then
    log "Mounting persistent multi-user Pi workers from ${PI_HOST}:${PI_WORKER_HOST_DATA_DIR}"
    ssh_host "${PI_HOST}" "pct stop ${PI_VMID} >/dev/null 2>&1 || true"
    ssh_host "${PI_HOST}" "pct set ${PI_VMID} --mp1 '${expected}'"
    ssh_host "${PI_HOST}" "pct start ${PI_VMID}"
    wait_for_lxc "${PI_HOST}" "${PI_VMID}"
  elif [[ "${mount}" != "${expected}"* ]]; then
    die "unexpected mp1 on LXC ${PI_VMID}: ${mount}; expected ${expected}"
  fi

  expected="${SAMBA_MOUNT_ROOT}/projects,mp=/var/lib/padstack/projects"
  mount="$(ssh_host "${PI_HOST}" "pct config ${PI_VMID} | sed -n 's/^mp2: //p'")"
  if [[ -z "${mount}" ]]; then
    log "Mounting isolated project tree read source at /var/lib/padstack/projects"
    ssh_host "${PI_HOST}" "pct stop ${PI_VMID} >/dev/null 2>&1 || true"
    ssh_host "${PI_HOST}" "pct set ${PI_VMID} --mp2 '${expected}'"
    ssh_host "${PI_HOST}" "pct start ${PI_VMID}"
    wait_for_lxc "${PI_HOST}" "${PI_VMID}"
  elif [[ "${mount}" != "${expected}"* ]]; then
    die "unexpected mp2 on LXC ${PI_VMID}: ${mount}; expected ${expected}"
  fi

  ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- test -d /var/lib/pi-workers" \
    || die "multi-user Pi persistent mount is not live"
  ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- test -d /var/lib/padstack/projects" \
    || die "Pi project source mount is not live"
}

sync_pi_files() {
  log "Syncing Pi runtime flake, upstream patch, and systemd unit to LXC ${PI_VMID}"
  ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- install -d -m 0755 /root/padstack-pi"
  tar -C "${PADSTACK_PROXMOX_DIR}/pi" -cf - . \
    | ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- tar -xf - -C /root/padstack-pi"
  tar -C "${PADSTACK_REPO_DIR}/docs/nginx/assets/fonts" -cf - roboto-mono-latin.woff2 \
    | ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- tar -xf - -C /root/padstack-pi"
}

sync_api_key() {
  if [[ -n "${OPENCODE_API_KEY:-}" ]]; then
    store_api_key "${OPENCODE_API_KEY}"
  fi

  ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- install -d -m 0700 /etc/padstack/pi"
  if [[ -s "${PI_API_KEY_FILE}" ]]; then
    local key
    key="$(tr -d '\r\n' < "${PI_API_KEY_FILE}")"
    validate_api_key "${key}" || die "invalid key in ${PI_API_KEY_FILE}"
    # The key travels over stdin, never as an SSH/process-list argument.
    printf 'OPENCODE_API_KEY=%s\n' "${key}" \
      | ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- bash -c 'umask 077; cat > /etc/padstack/pi/opencode.env; chmod 600 /etc/padstack/pi/opencode.env'"
  elif ! ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- test -f /etc/padstack/pi/opencode.env"; then
    warn "OpenCode Go key is not configured; run ./pi-103.sh set-key before starting a session"
    printf 'OPENCODE_API_KEY=\n' \
      | ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- bash -c 'umask 077; cat > /etc/padstack/pi/opencode.env; chmod 600 /etc/padstack/pi/opencode.env'"
  fi
}

sync_pi_broker_token() {
  padstack_ensure_control_secrets
  local token
  token="$(sed -n 's/^AGENT_TOKEN=//p' "${PADSTACK_STATE_DIR}/control-104.secrets")"
  [[ -n "${token}" ]] || die "missing AGENT_TOKEN in control secrets"
  printf 'PADSTACK_AGENT_TOKEN=%s\n' "${token}" \
    | ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- bash -c 'install -d -m 0755 /opt/padstack/pi-worker; umask 077; cat > /opt/padstack/pi-worker/broker.env; chmod 600 /opt/padstack/pi-worker/broker.env'"
  unset token
}

configure_firewall() {
  if ssh_host "${PI_HOST}" "pct exec ${PI_VMID} -- bash -c 'command -v ufw >/dev/null 2>&1'"; then
    log "Configuring ufw on LXC ${PI_VMID} (legacy Pi from LXC 100; workers/brokers from control ${CONTROL_IP})"
    pct_script "${PI_HOST}" "${PI_VMID}" "${NGINX_IP}" "${PI_PORT}" "${CONTROL_IP}" <<'EOF'
set -euo pipefail
ALLOW_IP="$1"; PORT="$2"; CONTROL_IP="$3"
ufw default deny incoming >/dev/null
ufw default allow outgoing >/dev/null
ufw allow from "${ALLOW_IP}" to any port "${PORT}" proto tcp >/dev/null
ufw allow from "${CONTROL_IP}" to any port 8193 proto tcp >/dev/null
ufw allow from "${CONTROL_IP}" to any port 8200:8204 proto tcp >/dev/null
ufw --force enable >/dev/null
EOF
  else
    die "ufw is not installed in LXC ${PI_VMID}; refusing to expose pi-web without a firewall"
  fi
}

setup_pi() {
  ensure_pi_lxc
  ensure_nix_in_lxc "${PI_HOST}" "${PI_VMID}"
  sync_pi_files
  sync_api_key
  sync_pi_broker_token

  log "Building and deploying Pi 1.12.0 and pi-web ${PI_WEB_VERSION} in LXC ${PI_VMID}"
  pct_script "${PI_HOST}" "${PI_VMID}" \
    "${PI_IP}" "${PI_PORT}" "${PI_DEFAULT_MODEL}" \
    "${PI_WEB_COMMIT}" "${PI_WEB_ARCHIVE_SHA256}" <<'EOF'
set -euo pipefail
export PATH="/nix/var/nix/profiles/default/bin:$PATH"
PI_IP="$1"; PI_PORT="$2"; DEFAULT_MODEL="$3"; WEB_COMMIT="$4"; WEB_SHA="$5"
cd /root/padstack-pi

install -d -m 0755 /opt/padstack
nix build "path:/root/padstack-pi#pi-runtime" --out-link /opt/padstack/pi-runtime
export PATH="/opt/padstack/pi-runtime/bin:$PATH"
export SSL_CERT_FILE="/opt/padstack/pi-runtime/etc/ssl/certs/ca-bundle.crt"
export GIT_SSL_CAINFO="${SSL_CERT_FILE}"

PATCH_SHA="$(sha256sum pi-web-0.15.9-padstack.patch | awk '{print $1}')"
SOURCE_KEY="${WEB_COMMIT}:${PATCH_SHA}"
CURRENT_KEY="$(cat .source-key 2>/dev/null || true)"
if [[ "${CURRENT_KEY}" != "${SOURCE_KEY}" || ! -f pi-web/package.json ]]; then
  log_download="pi-web-${WEB_COMMIT}.tar.gz"
  rm -rf pi-web "${log_download}"
  curl -fsSL --retry 3 "https://github.com/ravshansbox/pi-web/archive/${WEB_COMMIT}.tar.gz" -o "${log_download}"
  printf '%s  %s\n' "${WEB_SHA}" "${log_download}" | sha256sum -c -
  install -d -m 0755 pi-web
  tar -xzf "${log_download}" --strip-components=1 -C pi-web
  rm -f "${log_download}"
  (cd pi-web && git apply ../pi-web-0.15.9-padstack.patch)
  printf '%s\n' "${SOURCE_KEY}" > .source-key
fi

cd pi-web
install -d -m 0755 public/fonts
install -m 0644 ../roboto-mono-latin.woff2 public/fonts/roboto-mono-latin.woff2
pnpm install --frozen-lockfile
PI_WEB_BASE_PATH=/pi/ pnpm run build
# oxlint/oxfmt prebuilt binaries raise SIGILL on Wyse 5070 CPUs. Run the
# complete upstream check on opencode; keep target-side checks portable.
pnpm run typecheck
pnpm test
cd ..

rm -rf /opt/padstack/pi-web.new
install -d -m 0755 /opt/padstack/pi-web.new
cp -a pi-web/package.json pi-web/dist pi-web/build pi-web/node_modules /opt/padstack/pi-web.new/
rm -rf /opt/padstack/pi-web.old
if [[ -d /opt/padstack/pi-web ]]; then
  mv /opt/padstack/pi-web /opt/padstack/pi-web.old
fi
mv /opt/padstack/pi-web.new /opt/padstack/pi-web
rm -rf /opt/padstack/pi-web.old

if ! id -u pi >/dev/null 2>&1; then
  useradd --home-dir /var/lib/pi --shell /bin/bash pi
fi
# Mount points used inside each unprivileged bubblewrap worker namespace.
install -d -m 0755 /workspace /home/pi
install -d -m 0700 -o pi -g pi /var/lib/pi /var/lib/pi/workspaces /var/lib/pi/.pi /var/lib/pi/.pi/agent
if [[ ! -s /var/lib/pi/.pi/agent/settings.json ]]; then
  printf '{\n  "defaultProvider": "opencode-go",\n  "defaultModel": "%s"\n}\n' "${DEFAULT_MODEL}" \
    > /var/lib/pi/.pi/agent/settings.json
  chown pi:pi /var/lib/pi/.pi/agent/settings.json
  chmod 600 /var/lib/pi/.pi/agent/settings.json
fi

# Refresh model metadata without changing the Nix-managed Pi executable.
runuser -u pi -- env HOME=/var/lib/pi PATH="/opt/padstack/pi-runtime/bin:/usr/bin:/bin" \
  timeout 120 /opt/padstack/pi-runtime/bin/pi update --models \
  || echo 'warning: model metadata refresh failed; using the locked built-in catalogue' >&2

sed -e "s/__PI_IP__/${PI_IP}/g" -e "s/__PI_PORT__/${PI_PORT}/g" \
  pi-web.service > /etc/systemd/system/pi-web.service
chmod 644 /etc/systemd/system/pi-web.service
systemctl daemon-reload
systemctl enable pi-web.service >/dev/null 2>&1 || true
systemctl restart pi-web.service

READY=0
for _ in $(seq 1 60); do
  if ! systemctl is-active --quiet pi-web.service; then
    journalctl -u pi-web.service -n 100 --no-pager >&2 || true
    exit 1
  fi
  if curl -fsS --max-time 3 "http://${PI_IP}:${PI_PORT}/" 2>/dev/null | grep -q '<title>pi-web</title>'; then
    READY=1
    break
  fi
  sleep 1
done
if [[ "${READY}" -ne 1 ]]; then
  journalctl -u pi-web.service -n 120 --no-pager >&2 || true
  exit 1
fi
curl -fsS --max-time 5 "http://${PI_IP}:${PI_PORT}/" | grep -q 'src="/pi/assets/'
curl -fsS --max-time 5 "http://${PI_IP}:${PI_PORT}/api/sessions" >/dev/null

# Install/deploy the isolated multi-user Pi brokers without starting workers.
bash /root/padstack-pi/worker/install.sh >/dev/null
bash /root/padstack-pi/api-broker/install.sh >/dev/null
systemctl enable padstack-pi-worker-broker.service >/dev/null 2>&1 || true
systemctl restart padstack-pi-worker-broker.service opencode-broker.service
for _ in $(seq 1 20); do
  if curl -fsS --max-time 2 "http://${PI_IP}:8193/health" >/dev/null 2>&1; then
    break
  fi
  sleep 0.5
done
curl -fsS --max-time 3 "http://${PI_IP}:8193/health" >/dev/null
printf 'Pi runtime: '; /opt/padstack/pi-runtime/bin/pi --version
EOF
  configure_firewall
  log "Pi LXC ${PI_VMID} is ready at http://${PI_IP}:${PI_PORT}/ (public path /pi/)"
}

status_pi() {
  local st
  st="$(lxc_status "${PI_HOST}" "${PI_VMID}")"
  printf 'LXC %s on %s: %s\n' "${PI_VMID}" "${PI_HOST}" "${st}"
  if [[ "${st}" != "running" ]]; then
    return 1
  fi
  pct_script "${PI_HOST}" "${PI_VMID}" "${PI_IP}" "${PI_PORT}" <<'EOF'
set -u
PI_IP="$1"; PI_PORT="$2"
printf 'services: pi-web=%s worker-broker=%s opencode-broker=%s\n' \
  "$(systemctl is-active pi-web 2>/dev/null || true)" \
  "$(systemctl is-active padstack-pi-worker-broker 2>/dev/null || true)" \
  "$(systemctl is-active opencode-broker 2>/dev/null || true)"
printf 'Pi runtime: '; /opt/padstack/pi-runtime/bin/pi --version 2>/dev/null || echo unavailable
if grep -q '^OPENCODE_API_KEY=.\+' /etc/padstack/pi/opencode.env 2>/dev/null; then
  echo 'OpenCode Go key: configured'
else
  echo 'OpenCode Go key: NOT configured'
fi
printf 'persistent mount: '; awk '$2 == "/var/lib/pi" {print $1 " -> " $2}' /proc/mounts
printf 'worker mount: '; awk '$2 == "/var/lib/pi-workers" {print $1 " -> " $2}' /proc/mounts
printf 'project mount: '; awk '$2 == "/var/lib/padstack/projects" {print $1 " -> " $2}' /proc/mounts
printf 'worker broker: '; curl -fsS --max-time 5 "http://${PI_IP}:8193/health" 2>/dev/null || { echo 'unavailable'; exit 1; }
printf '\n'
systemctl is-active --quiet padstack-pi-worker-broker opencode-broker
body="$(curl -fsS --max-time 10 "http://${PI_IP}:${PI_PORT}/" 2>/dev/null || true)"
if grep -q '<title>pi-web</title>' <<<"${body}" && grep -q 'src="/pi/assets/' <<<"${body}"; then
  printf 'HTTP 200 http://%s:%s/ (checked inside LXC)\n' "${PI_IP}" "${PI_PORT}"
  exit 0
fi
printf 'HTTP check FAILED inside LXC for http://%s:%s/\n' "${PI_IP}" "${PI_PORT}" >&2
exit 1
EOF
}

set_key() {
  lxc_ensure_running "${PI_HOST}" "${PI_VMID}"
  local key
  read -r -s -p 'OpenCode Go API key: ' key
  echo
  store_api_key "${key}"
  unset key
  sync_api_key
  pct_script "${PI_HOST}" "${PI_VMID}" <<'EOF'
systemctl restart pi-web.service opencode-broker.service
EOF
  log "OpenCode Go key installed without writing it to the repository"
  status_pi
}

teardown_pi() {
  confirm "Destroy LXC ${PI_VMID} (${PI_HOSTNAME}) on ${PI_HOST}? Persistent data on ${PI_HOST}:${PI_HOST_DATA_DIR} and ${PI_WORKER_HOST_DATA_DIR} is preserved." \
    || { warn "teardown cancelled"; return 0; }
  lxc_destroy "${PI_HOST}" "${PI_VMID}"
}

case "${ACTION}" in
  setup) setup_pi ;;
  status) status_pi ;;
  set-key) set_key ;;
  teardown) teardown_pi ;;
  recreate)
    confirm "Destroy and recreate LXC ${PI_VMID} (${PI_HOSTNAME}) on ${PI_HOST}? Legacy and multi-user Pi sessions/workspaces are preserved on wyse3." \
      || { warn "recreate cancelled"; exit 0; }
    lxc_destroy "${PI_HOST}" "${PI_VMID}"
    setup_pi
    ;;
  -h|--help|help) usage ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac
