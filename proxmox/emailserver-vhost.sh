#!/usr/bin/env bash
# Deploy/verify the emailserver nginx vhost and themed 401 assets for dev.padstack.co.uk.
# Usage: emailserver-vhost.sh {deploy|status}

set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
. "${SCRIPT_DIR}/lib.sh"

usage() {
  cat <<'EOF'
Usage: emailserver-vhost.sh <command>

Commands:
  deploy   Install the emailserver vhost and themed 401 page/assets, test and reload nginx
  status   Check nginx config, auth challenge, and basic page availability
EOF
}

ACTION="${1:-deploy}"
[[ -n "${ACTION}" ]] || { usage; exit 1; }

require_cmd ssh tar
padstack_ssh_init

VHOST_SRC="${PADSTACK_PROXMOX_DIR}/nginx/emailserver-zz-dev-padstack-co.uk.conf"

deploy_vhost() {
  [[ -f "${VHOST_SRC}" ]] || die "missing vhost template: ${VHOST_SRC}"
  log "Deploying themed 401 page/assets to ${EMAILSERVER_HOST}"
  ssh_host "${EMAILSERVER_HOST}" "rm -rf /var/www/dev-padstack-auth && mkdir -p /var/www/dev-padstack-auth"
  tar -C "${PADSTACK_REPO_DIR}/docs/nginx" -cf - 401.html assets \
    | ssh_host "${EMAILSERVER_HOST}" "tar -xf - -C /var/www/dev-padstack-auth"
  ssh_host "${EMAILSERVER_HOST}" "chmod 755 /var/www/dev-padstack-auth /var/www/dev-padstack-auth/assets /var/www/dev-padstack-auth/assets/fonts && find /var/www/dev-padstack-auth -type f -exec chmod 644 {} +"

  ssh_host "${EMAILSERVER_HOST}" "test -r /etc/nginx/.htpasswd-dev-padstack" \
    || die "missing /etc/nginx/.htpasswd-dev-padstack on ${EMAILSERVER_HOST}; create Basic Auth credentials first"

  log "Installing emailserver nginx vhost"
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
echo "Basic Auth challenge:"
curl -sSI https://dev.padstack.co.uk/ | tr -d '\r' | grep -iE '^(HTTP/|www-authenticate:)'
echo "Theme 401 assets:"
curl -sSI https://dev.padstack.co.uk/_padstack-auth/padstack-mark.svg | tr -d '\r' | head -n 1
EOF
  return "${rc}"
}

case "${ACTION}" in
  deploy) deploy_vhost ;;
  status) status_vhost ;;
  -h|--help|help) usage ;;
  *) usage >&2; die "unknown command: ${ACTION}" ;;
esac
