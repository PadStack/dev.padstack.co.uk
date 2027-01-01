#!/usr/bin/env bash
# Deploy/verify the public TLS vhost for dev.padstack.co.uk. Per-user auth lives in the control plane.
# Usage: emailserver-vhost.sh {deploy|status}

set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
. "${SCRIPT_DIR}/lib.sh"

usage() {
  cat <<'EOF'
Usage: emailserver-vhost.sh <command>

Commands:
  deploy   Install the public TLS vhost, test, and reload nginx
  status   Check nginx config, session enforcement, and public login availability
EOF
}

ACTION="${1:-deploy}"
[[ -n "${ACTION}" ]] || { usage; exit 1; }

require_cmd ssh tar
padstack_ssh_init

VHOST_SRC="${PADSTACK_PROXMOX_DIR}/nginx/emailserver-zz-dev-padstack-co.uk.conf"

deploy_vhost() {
  [[ -f "${VHOST_SRC}" ]] || die "missing vhost template: ${VHOST_SRC}"
  log "Installing the public TLS vhost (per-user auth is enforced by the control plane)"
  ssh_host "${EMAILSERVER_HOST}" "cp -a /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf /root/zz-dev-padstack-co.uk.conf.bak.\$(date +%Y%m%d%H%M%S) 2>/dev/null || true"
  ssh_host "${EMAILSERVER_HOST}" "cat > /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf && chmod 644 /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf" < "${VHOST_SRC}"

  log "Testing and reloading nginx on ${EMAILSERVER_HOST}"
  ssh_host "${EMAILSERVER_HOST}" "nginx -t && systemctl reload nginx"
  status_vhost
}

status_vhost() {
  local rc=0
  ssh_host "${EMAILSERVER_HOST}" "bash -s" <<'EOF' || rc=$?
set -euo pipefail
nginx -t
systemctl is-active nginx
echo "MIAB hashes:"
sha256sum /etc/nginx/conf.d/local.conf /etc/nginx/conf.d/ssl.conf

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

fetch_page() {
  local path="$1" raw
  raw="$(curl -sS --max-time 10 -D - -o /dev/null -w '\n%{http_code}' "https://dev.padstack.co.uk${path}")"
  PAGE_CODE="${raw##*$'\n'}"
  PAGE_HEADERS="${raw%$'\n'*}"
}

echo "Public dashboard/login pages:"
fetch_page /login.html
for _ in $(seq 1 20); do
  [[ "${PAGE_CODE}" == "200" ]] && break
  sleep 0.25
  fetch_page /login.html
done
printf '%s /login.html\n' "${PAGE_CODE}"
[[ "${PAGE_CODE}" == "200" ]]
check_isolation_headers /login.html "${PAGE_HEADERS}"

fetch_page /
printf '%s /\n' "${PAGE_CODE}"
[[ "${PAGE_CODE}" == "200" ]]
check_isolation_headers / "${PAGE_HEADERS}"

echo "Control-plane session enforcement:"
curl -sS -o /dev/null -w '%{http_code} /api/workspace (401 expected)\n' https://dev.padstack.co.uk/api/workspace
EOF
  return "${rc}"
}

case "${ACTION}" in
  deploy) deploy_vhost ;;
  status) status_vhost ;;
  -h|--help|help) usage ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac
