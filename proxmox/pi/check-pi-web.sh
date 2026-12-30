#!/usr/bin/env bash
# Run the complete pi-web check on opencode (oxlint/oxfmt SIGILL on Wyse 5070).
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../config.env
. "${SCRIPT_DIR}/../config.env"

for cmd in curl tar git sha256sum nix; do
  command -v "${cmd}" >/dev/null 2>&1 || { echo "missing command: ${cmd}" >&2; exit 1; }
done

WORK="$(mktemp -d "${TMPDIR:-/tmp}/padstack-pi-web-check.XXXXXX")"
trap 'rm -rf "${WORK}"' EXIT
ARCHIVE="${WORK}/pi-web.tar.gz"
SOURCE="${WORK}/source"

curl -fsSL --retry 3 \
  "https://github.com/ravshansbox/pi-web/archive/${PI_WEB_COMMIT}.tar.gz" -o "${ARCHIVE}"
printf '%s  %s\n' "${PI_WEB_ARCHIVE_SHA256}" "${ARCHIVE}" | sha256sum -c -
install -d -m 0755 "${SOURCE}" "${SOURCE}/public/fonts"
tar -xzf "${ARCHIVE}" --strip-components=1 -C "${SOURCE}"
git -C "${SOURCE}" apply "${SCRIPT_DIR}/pi-web-0.15.9-padstack.patch"
install -m 0644 "${SCRIPT_DIR}/../../docs/nginx/assets/fonts/roboto-mono-latin.woff2" \
  "${SOURCE}/public/fonts/roboto-mono-latin.woff2"

cd "${SOURCE}"
nix shell nixpkgs#nodejs_22 nixpkgs#pnpm -c bash -c '
  set -euo pipefail
  pnpm install --frozen-lockfile
  PI_WEB_BASE_PATH=/pi/ pnpm run build
  pnpm run check
  grep -q "/pi/fonts/roboto-mono-latin.woff2" dist/assets/*.css
  test -f dist/fonts/roboto-mono-latin.woff2
  ! grep -Rqs "fonts.googleapis.com" dist
'
