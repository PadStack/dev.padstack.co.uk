#!/usr/bin/env bash
# Manage the nginx / WireGuard / PadStack Dev dashboard LXC (VMID 100 on wyse1).
# Usage: nginx-100.sh {setup|status|teardown|recreate} [--yes]

set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
. "${SCRIPT_DIR}/lib.sh"

usage() {
  cat <<'EOF'
Usage: nginx-100.sh <command> [--yes]

Commands:
  setup      Create or convert LXC 100, install Nix nginx/WireGuard, deploy dashboard + app routes
  status     Show container/service/WireGuard/HTTP status
  teardown   Stop and destroy LXC 100
  recreate   Destroy LXC 100, then run setup from scratch (reuses stored WireGuard key)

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

WG_KEY_FILE="${PADSTACK_STATE_DIR}/nginx-100-wg.key"

valid_wg_key() {
  [[ "${1:-}" =~ ^[A-Za-z0-9+/]{43}=$ ]]
}

ensure_state_dir() {
  install -d -m 0700 "${PADSTACK_STATE_DIR}"
}

ensure_wg_private_key() {
  ensure_state_dir
  if [[ -s "${WG_KEY_FILE}" ]]; then
    local existing
    existing="$(tr -d '\r\n' < "${WG_KEY_FILE}")"
    if valid_wg_key "${existing}"; then
      return 0
    fi
    die "invalid WireGuard private key in ${WG_KEY_FILE}"
  fi

  # Preserve the existing LXC key on first conversion/setup if possible.
  if lxc_exists "${NGINX_HOST}" "${NGINX_VMID}"; then
    if [[ "$(lxc_status "${NGINX_HOST}" "${NGINX_VMID}")" != "running" ]]; then
      lxc_ensure_running "${NGINX_HOST}" "${NGINX_VMID}" || true
    fi
    local old_key
    old_key="$(ssh_host "${NGINX_HOST}" "pct exec ${NGINX_VMID} -- sed -n 's/^PrivateKey = //p' /etc/wireguard/wg0.conf" 2>/dev/null | tr -d '\r\n' || true)"
    if valid_wg_key "${old_key}"; then
      log "Preserving existing WireGuard private key for LXC ${NGINX_VMID}"
      (umask 077; printf '%s\n' "${old_key}" > "${WG_KEY_FILE}")
      chmod 600 "${WG_KEY_FILE}"
      return 0
    fi
  fi

  log "Generating a new WireGuard private key in ${WG_KEY_FILE}"
  local new_key
  new_key="$(python3 - <<'PY'
import base64, os
k = bytearray(os.urandom(32))
k[0] &= 248
k[31] &= 127
k[31] |= 64
print(base64.b64encode(bytes(k)).decode())
PY
)"
  valid_wg_key "${new_key}" || die "failed to generate a valid WireGuard key"
  (umask 077; printf '%s\n' "${new_key}" > "${WG_KEY_FILE}")
  chmod 600 "${WG_KEY_FILE}"
}

ensure_nginx_lxc() {
  if ! lxc_exists "${NGINX_HOST}" "${NGINX_VMID}"; then
    lxc_create "${NGINX_HOST}" "${NGINX_VMID}" "${NGINX_HOSTNAME}" "${NGINX_IP}" \
      "${NGINX_CORES}" "${NGINX_MEMORY}" "${NGINX_SWAP}" "${NGINX_DISK_GB}" 1
    return 0
  fi
  lxc_ensure_running "${NGINX_HOST}" "${NGINX_VMID}"
  local net0
  net0="$(ssh_host "${NGINX_HOST}" "pct config ${NGINX_VMID} | sed -n 's/^net0: //p'")"
  if [[ "${net0}" != *"ip=${NGINX_IP}/${PVE_CIDR}"* ]]; then
    log "Changing LXC ${NGINX_VMID} LAN address to static ${NGINX_IP}/${PVE_CIDR}"
    local hwaddr=""
    hwaddr="$(sed -n 's/.*hwaddr=\([^,]*\).*/\1/p' <<<"${net0}" || true)"
    local net="name=eth0,bridge=${PVE_BRIDGE}"
    [[ -n "${hwaddr}" ]] && net+=",hwaddr=${hwaddr}"
    net+=",ip=${NGINX_IP}/${PVE_CIDR},gw=${PVE_GATEWAY},type=veth"
    ssh_host "${NGINX_HOST}" "pct stop ${NGINX_VMID} >/dev/null 2>&1 || true"
    ssh_host "${NGINX_HOST}" "pct set ${NGINX_VMID} --net0 ${net}"
    ssh_host "${NGINX_HOST}" "pct start ${NGINX_VMID}"
    wait_for_lxc "${NGINX_HOST}" "${NGINX_VMID}"
    pct_script "${NGINX_HOST}" "${NGINX_VMID}" "${NGINX_IP}" "${PVE_CIDR}" "${PVE_GATEWAY}" <<'EOF'
set -euo pipefail
IP="$1"; CIDR="$2"; GW="$3"
cat > /etc/systemd/network/eth0.network <<NET
[Match]
Name = eth0

[Network]
Description = Interface eth0 autoconfigured by PVE
Address = ${IP}/${CIDR}
Gateway = ${GW}
DHCP = no
IPv6AcceptRA = false
NET
networkctl reload || true
networkctl reconfigure eth0 || true
EOF
    sleep 1
  fi
}

sync_nginx_files() {
  log "Syncing nginx/WireGuard runtime and config to LXC ${NGINX_VMID}"
  ssh_host "${NGINX_HOST}" "pct exec ${NGINX_VMID} -- mkdir -p /root/padstack-proxmox /var/www/dev.padstack.co.uk"
  tar -C "${PADSTACK_PROXMOX_DIR}" -cf - flake.nix flake.lock nginx \
    | ssh_host "${NGINX_HOST}" "pct exec ${NGINX_VMID} -- tar -xf - -C /root/padstack-proxmox"
  tar -C "${PADSTACK_REPO_DIR}/docs/nginx" -cf - index.html login.html admin.html assets \
    | ssh_host "${NGINX_HOST}" "pct exec ${NGINX_VMID} -- tar -xf - -C /var/www/dev.padstack.co.uk"
}

sync_emailserver_wg_peer() {
  local pubkey="$1"
  log "Ensuring emailserver WireGuard peer matches LXC ${NGINX_VMID}"
  local changed
  changed="$(ssh_host "${EMAILSERVER_HOST}" python3 - "${pubkey}" <<'PY'
import base64, os, pathlib, re, subprocess, sys, time
new_key = sys.argv[1]
if len(new_key) != 44 or not new_key.endswith('='):
    raise SystemExit('invalid public key passed')
conf = pathlib.Path('/etc/wireguard/wg0.conf')
text = conf.read_text()
lines = text.splitlines()
peer_idx = [i for i, line in enumerate(lines) if line.strip() == '[Peer]']
if len(peer_idx) != 1:
    raise SystemExit(f'expected exactly one [Peer] section in {conf}, found {len(peer_idx)}')
idx = peer_idx[0] + 1
key_idx = None
for i in range(idx, len(lines)):
    s = lines[i].strip()
    if s.startswith('[') and s.endswith(']'):
        break
    if re.match(r'^PublicKey\s*=', s):
        key_idx = i
        break
if key_idx is None:
    raise SystemExit('no PublicKey in [Peer] section')
old_line = lines[key_idx]
current = re.sub(r'^PublicKey\s*=\s*', '', old_line.strip())
if current == new_key:
    print('unchanged')
    raise SystemExit(0)
backup = pathlib.Path('/root') / f'wireguard-wg0.conf.bak.{time.strftime("%Y%m%d%H%M%S")}'
backup.write_bytes(conf.read_bytes())
os.chmod(backup, 0o600)
lines[key_idx] = f'PublicKey = {new_key}'
tmp = conf.with_name('wg0.conf.tmp')
tmp.write_text('\n'.join(lines) + '\n')
os.chmod(tmp, 0o600)
os.replace(tmp, conf)
if subprocess.run(['systemctl', 'is-active', '--quiet', 'wg-quick@wg0']).returncode == 0:
    subprocess.run(['bash', '-c', 'wg-quick strip wg0 > /run/wg0.syncconf && wg syncconf wg0 /run/wg0.syncconf && rm -f /run/wg0.syncconf'], check=True)
else:
    subprocess.run(['systemctl', 'restart', 'wg-quick@wg0'], check=True)
print('changed')
PY
)"
  log "Emailserver WireGuard peer: ${changed}"
  if ! ssh_host "${EMAILSERVER_HOST}" "ufw status | grep -q '51820/udp'"; then
    log "Allowing 51820/udp in emailserver ufw"
    ssh_host "${EMAILSERVER_HOST}" "ufw allow 51820/udp comment 'WireGuard dev.padstack.co.uk' >/dev/null"
  fi
}

setup_nginx() {
  ensure_wg_private_key
  ensure_nginx_lxc
  ensure_nix_in_lxc "${NGINX_HOST}" "${NGINX_VMID}"
  sync_nginx_files

  log "Installing Nix nginx/WireGuard runtime in LXC ${NGINX_VMID}"
  pct_script "${NGINX_HOST}" "${NGINX_VMID}" "${NGINX_IP}" "${PVE_CIDR}" "${PVE_GATEWAY}" <<'EOF'
set -euo pipefail
export PATH="/nix/var/nix/profiles/default/bin:$PATH"
NGINX_IP="$1"; CIDR="$2"; GW="$3"
export DEBIAN_FRONTEND=noninteractive

# Ensure Nix-managed packages replace any base-image apt nginx/wireguard.
if dpkg -s nginx >/dev/null 2>&1 || dpkg -s wireguard-tools >/dev/null 2>&1; then
  systemctl stop nginx wg-quick@wg0 >/dev/null 2>&1 || true
  apt-get update -qq
  apt-get remove -y -qq nginx nginx-common nginx-core wireguard-tools >/dev/null 2>&1 || true
fi
systemctl stop nginx wg-quick@wg0 >/dev/null 2>&1 || true
ip link del wg0 >/dev/null 2>&1 || true

install -d -m 0755 /opt/padstack
nix build "path:/root/padstack-proxmox#infra-runtime" --out-link /opt/padstack/runtime
[[ -x /opt/padstack/runtime/bin/nginx ]]
[[ -x /opt/padstack/runtime/bin/wg-quick ]]
[[ -x /opt/padstack/runtime/bin/wg ]]

install -d -m 0755 /etc/nginx/sites-available /etc/nginx/sites-enabled /etc/nginx/conf.d /var/log/nginx
install -d -o www-data -g www-data -m 0755 /var/lib/nginx /var/lib/nginx/body /var/lib/nginx/proxy /var/lib/nginx/fastcgi /var/lib/nginx/uwsgi /var/lib/nginx/scgi
install -m 0644 /root/padstack-proxmox/nginx/nginx.conf /etc/nginx/nginx.conf
install -m 0644 /root/padstack-proxmox/nginx/dev.padstack.co.uk /etc/nginx/sites-available/dev.padstack.co.uk
ln -sfn /etc/nginx/sites-available/dev.padstack.co.uk /etc/nginx/sites-enabled/dev.padstack.co.uk
rm -f /etc/nginx/sites-enabled/default

install -m 0644 /root/padstack-proxmox/nginx/nginx.service /etc/systemd/system/nginx.service
install -m 0644 /root/padstack-proxmox/nginx/wg-quick@.service /etc/systemd/system/wg-quick@.service

chmod 755 /var/www/dev.padstack.co.uk /var/www/dev.padstack.co.uk/assets /var/www/dev.padstack.co.uk/assets/fonts
find /var/www/dev.padstack.co.uk -type f -exec chmod 644 {} +

# Make sure the static LAN config exists (not needed on a freshly created container
# but keeps setup idempotent on converted containers).
if ! grep -q "Address = ${NGINX_IP}/${CIDR}" /etc/systemd/network/eth0.network 2>/dev/null; then
  cat > /etc/systemd/network/eth0.network <<NET
[Match]
Name = eth0

[Network]
Description = Interface eth0 autoconfigured by PVE
Address = ${NGINX_IP}/${CIDR}
Gateway = ${GW}
DHCP = no
IPv6AcceptRA = false
NET
  networkctl reload || true
  networkctl reconfigure eth0 || true
fi
EOF

  # Write WireGuard config over stdin so the private key is not in a command line.
  ssh_host "${NGINX_HOST}" "pct exec ${NGINX_VMID} -- install -d -m 0755 /etc/wireguard"
  local private_key
  private_key="$(tr -d '\r\n' < "${WG_KEY_FILE}")"
  (
    umask 077
    printf '[Interface]\nAddress = %s/30\nPrivateKey = %s\n\n[Peer]\nPublicKey = %s\nEndpoint = %s\nAllowedIPs = %s/32\nPersistentKeepalive = 25\n' \
      "${WG_LXC_IP}" "${private_key}" "${WG_EMAILSERVER_PUBLIC_KEY}" "${WG_ENDPOINT}" "${WG_SERVER_IP}"
  ) | ssh_host "${NGINX_HOST}" "pct exec ${NGINX_VMID} -- bash -c 'umask 077; cat > /etc/wireguard/wg0.conf && chmod 600 /etc/wireguard/wg0.conf'"

  local lxc_pubkey
  lxc_pubkey="$(pct_script "${NGINX_HOST}" "${NGINX_VMID}" <<'EOF'
set -euo pipefail
sed -n 's/^PrivateKey = //p' /etc/wireguard/wg0.conf | /opt/padstack/runtime/bin/wg pubkey
EOF
)"
  lxc_pubkey="$(tr -d '\r\n' <<<"${lxc_pubkey}")"
  valid_wg_key "${lxc_pubkey}" || die "failed to derive LXC WireGuard public key"

  sync_emailserver_wg_peer "${lxc_pubkey}"

  log "Starting Nix WireGuard and nginx in LXC ${NGINX_VMID}"
  pct_script "${NGINX_HOST}" "${NGINX_VMID}" <<'EOF'
set -euo pipefail
systemctl daemon-reload
systemctl enable wg-quick@wg0.service nginx.service >/dev/null 2>&1 || true
systemctl restart wg-quick@wg0.service
systemctl restart nginx.service
EOF

  # Wait for the tunnel and for nginx to answer.
  local i ready=0
  for i in $(seq 1 30); do
    if pct_script "${NGINX_HOST}" "${NGINX_VMID}" <<'EOF' >/dev/null 2>&1
set -euo pipefail
ping -c 1 -W 1 10.210.55.1 >/dev/null
curl -fsS --max-time 3 -H 'Host: dev.padstack.co.uk' http://10.210.55.2/ | grep -q '<title>PadStack Dev</title>'
EOF
    then
      ready=1
      break
    fi
    sleep 1
  done
  if [[ "${ready}" -ne 1 ]]; then
    pct_script "${NGINX_HOST}" "${NGINX_VMID}" <<'EOF' >&2 || true
systemctl status wg-quick@wg0 nginx --no-pager || true
ip -4 addr show wg0 || true
/opt/padstack/runtime/bin/nginx -t -c /etc/nginx/nginx.conf || true
EOF
    die "LXC ${NGINX_VMID} WireGuard/nginx did not become ready"
  fi

  # Check the app proxy routes if the app LXCs are already running.
  pct_script "${NGINX_HOST}" "${NGINX_VMID}" <<'EOF' || true
for app in syson pcbjam pi; do
  code=$(curl -sS -o /dev/null -w '%{http_code}' --max-time 5 -H 'Host: dev.padstack.co.uk' "http://10.210.55.2/${app}/" || true)
  printf 'proxy /%s/ -> HTTP %s\n' "${app}" "${code}" >&2
done
EOF
  log "nginx LXC ${NGINX_VMID} is ready on WireGuard ${WG_LXC_IP} (LAN ${NGINX_IP})"
}

status_nginx() {
  local st
  st="$(lxc_status "${NGINX_HOST}" "${NGINX_VMID}")"
  printf 'LXC %s on %s: %s\n' "${NGINX_VMID}" "${NGINX_HOST}" "${st}"
  if [[ "${st}" != "running" ]]; then
    return 1
  fi
  pct_script "${NGINX_HOST}" "${NGINX_VMID}" <<'EOF'
set -u
printf 'services: nginx=%s wg-quick@wg0=%s\n' \
  "$(systemctl is-active nginx 2>/dev/null || true)" \
  "$(systemctl is-active wg-quick@wg0 2>/dev/null || true)"
printf 'nginx binary: %s\n' "$(readlink -f /opt/padstack/runtime/bin/nginx)"
printf 'wg peer: %s\n' "$(/opt/padstack/runtime/bin/wg show wg0 latest-handshakes 2>/dev/null | awk '{print $2}' || true)"
EOF
  local rc=0
  pct_script "${NGINX_HOST}" "${NGINX_VMID}" <<'EOF' || rc=$?
set -euo pipefail
check_isolation_headers() {
  local path="$1" headers="$2" header count
  for header in "Cross-Origin-Opener-Policy: same-origin" "Cross-Origin-Embedder-Policy: require-corp"; do
    count="$(printf '%s\n' "${headers}" | tr -d '\r' | grep -ic "^${header}$" || true)"
    if [[ "${count}" != "1" ]]; then
      echo "${path}: expected exactly one '${header}', got ${count}" >&2
      return 1
    fi
  done
}
curl -fsS --max-time 5 -H 'Host: dev.padstack.co.uk' http://10.210.55.2/ | grep -q '<title>PadStack Dev</title>'
echo "dashboard: HTTP 200 (inside LXC)"
for page in / /login.html; do
  page_headers="$(curl -fsS --max-time 5 -D - -o /dev/null -H 'Host: dev.padstack.co.uk' "http://10.210.55.2${page}")"
  check_isolation_headers "${page}" "${page_headers}"
  echo "${page}: COOP/COEP present (via LXC 100)"
done
for app in syson pcbjam pi; do
  raw="$(curl -sS --max-time 10 -D - -o /dev/null -w '\n%{http_code}' -H 'Host: dev.padstack.co.uk' "http://10.210.55.2/${app}/")"
  code="${raw##*$'\n'}"
  headers="${raw%$'\n'*}"
  [[ "${code}" == "401" ]] || { echo "/${app}/ expected unauthenticated 401, got ${code}" >&2; exit 1; }
  echo "/${app}/: HTTP 401 without a PadStack session (via LXC 100)"
  if [[ "${app}" != "pcbjam" ]]; then
    check_isolation_headers "/${app}/" "${headers}"
  fi
done
EOF
  return "${rc}"
}

teardown_nginx() {
  confirm "Destroy LXC ${NGINX_VMID} (${NGINX_HOSTNAME}) on ${NGINX_HOST}? The stored WireGuard key will be kept." \
    || { warn "teardown cancelled"; return 0; }
  lxc_destroy "${NGINX_HOST}" "${NGINX_VMID}"
}

case "${ACTION}" in
  setup) setup_nginx ;;
  status) status_nginx ;;
  teardown) teardown_nginx ;;
  recreate)
    ensure_wg_private_key
    confirm "Destroy and recreate LXC ${NGINX_VMID} (${NGINX_HOSTNAME}) on ${NGINX_HOST}? Data in the LXC will be lost." \
      || { warn "recreate cancelled"; exit 0; }
    lxc_destroy "${NGINX_HOST}" "${NGINX_VMID}"
    setup_nginx
    ;;
  -h|--help|help) usage ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac
