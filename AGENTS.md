# AGENTS.md — PadStack Dev

## Scope and architecture

- This repo contains only the public dashboard (`docs/nginx/`) and scripted Proxmox infrastructure/config (`proxmox/`). SysON and PCBJam source lives outside this repo on `opencode` at `/root/SysON` and `/root/PCBJam`.
- Read `proxmox/README.md` (container lifecycle) and `docs/nginx/README.md` (public nginx/auth/TLS) before changing infrastructure.
- Traffic flow: browser → `emailserver` MIAB nginx (TLS + Basic Auth + themed 401) → WireGuard `10.210.55.1`↔`10.210.55.2` → LXC 100 `nginx` on `wyse1` (`192.168.4.200`) → LXC 101 SysON on `wyse2` (`192.168.4.201:8080`), LXC 102 PCBJam on `wyse1` (`192.168.4.202:3048`), and LXC 103 Pi on `wyse3` (`192.168.4.203:8192`).
- LXC 100 nginx strips `/syson/`, `/pcbjam/`, and `/pi/` prefixes via trailing-slash `proxy_pass`; upstream apps depend on this. Keep `absolute_redirect off`. Pi also needs mapped WebSocket upgrade headers on both nginx layers.
- Tailscale Serve `/syson` and `/pcbjam` on `opencode` are retired (404 is intentional). Old `opencode` `syson`/`syson-postgres`/`pcbjam` services are disabled and their data untouched. Do not reintroduce Tailscale for dev apps.
- Nix manages runtime dependencies in all four LXCs (installed by scripts; apt only bootstraps Nix). LXC 100 runs Nix nginx/wireguard from `/opt/padstack/runtime` via custom systemd units, not apt packages.
- Pi Web 0.15.9 uses a checked-in patch for `/pi/` base paths and the locked Nix Pi 1.12.0 binary; do not restore its upstream `npx ...@latest` backend. It runs as user `pi`, not root.

## Operations (run from `opencode` as root)

- Scripts SSH to `wyse1`, `wyse2`, `wyse3`, `emailserver`. They copy the source SSH key to a temp mode-600 file because raw `ssh` here can fail when key mode/ACL changes. They try `~/.ssh/id_ed25519` then `/etc/ssh/wyse-keys/id_ed25519`; override with `SSH_KEY_SOURCE`.
- From `/root/padstack_dev/proxmox`:
  - `./all.sh status`
  - `./all.sh setup` (idempotent; order: SysON 101 → PCBJam 102 → Pi 103 → nginx 100 → emailserver vhost)
  - `./syson-101.sh|pcbjam-102.sh|pi-103.sh|nginx-100.sh {setup|status|teardown|recreate} [--yes]`
  - `./pi-103.sh set-key` (interactive OpenCode Go key setup; never commit the key)
  - `./emailserver-vhost.sh {deploy|status}`
- Do not run destructive `teardown`/`recreate --yes` unless the user asked; they destroy container data. SysON starts with an empty database; no data migration is performed. SysON takes ~30s to become ready after boot.
- Defaults live in `proxmox/config.env` (env-overridable). Fixed IPs `.200/.201/.202/.203` must stay free/reserved; setup aborts if an IP responds.
- WireGuard key is preserved outside Git at `/var/lib/padstack-proxmox/nginx-100-wg.key` (mode 600). `nginx-100.sh` syncs the emailserver peer key. Never commit keys/passwords.
- Pi's OpenCode key is at `/var/lib/padstack-proxmox/pi-103-opencode-api-key` (mode 600). Pi sessions/workspaces persist at `wyse3:/var/lib/padstack/pi-103` → `/var/lib/pi`; teardown/recreate preserves them. Do not delete that host directory without explicit user approval.
- Edit source configs in `proxmox/nginx/` and deploy via scripts. Live files: emailserver vhost `/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf`, 401 assets `/var/www/dev-padstack-auth`, htpasswd `/etc/nginx/.htpasswd-dev-padstack` (preserve; never overwrite). Dashboard edits deploy with `./nginx-100.sh setup`; 401-page edits deploy with `./emailserver-vhost.sh deploy`.

## Emailserver / MIAB constraints

- Never edit MIAB-managed `/etc/nginx/conf.d/local.conf` or `ssl.conf`. Verify SHA256 after changes: `local.conf` `2554fd3b18e48cd16488e112e0efccf5dcadad7d0d4739a35f50b9fabcb07072`, `ssl.conf` `90e6168feffb52137644711e047897b062d6acb46961d6670be99dc083955f7b`.
- Emailserver nginx is 1.18; the `zz-` vhost sorts after `local.conf` to keep MIAB as default server.
- Keep ACME HTTP-01 on port 80 unauthenticated. Certbot 1.21 may sleep on non-interactive runs; use `certbot renew --dry-run --no-random-sleep-on-renew`.
- Nginx preserves the `WWW-Authenticate` header from `auth_basic`; do not add a second one to the 401 location.
- After vhost changes verify `nginx -t`, MIAB services/sites, existing `local.conf`/`ssl.conf` hashes, and mail listeners.

## Git and Nix quirks

- Repo uses Git SHA-256 object format (`git rev-parse --show-object-format` = `sha256`); do not reinitialize as SHA-1. Nix flake commands against the git repo can fail with a SHA-1 hash-length error; use `path:/root/padstack_dev#...` or operate from a non-git copy. `proxmox/flake.lock` pins LXC 100's runtime; `proxmox/pi/flake.lock` pins Pi; SysON/PCBJam use their own flakes in `/root/SysON` and `/root/PCBJam`.
- No test suite or CI in this repo. Verify with `./all.sh status`, public checks in `docs/nginx/README.md` (Basic Auth required), and headless-browser checks for the dashboard/apps. Pi also needs a WebSocket prompt/model-switch test and a persistence marker across recreate. Run `proxmox/pi/check-pi-web.sh` on `opencode`: oxlint/oxfmt binaries SIGILL on Wyse 5070; container setup uses portable build/typecheck/Node tests. First PCBJam build in a fresh LXC downloads a ~792 MB CDN mirror via `deploy/selfhost/fetch-cdn.mjs` and can take several minutes.
