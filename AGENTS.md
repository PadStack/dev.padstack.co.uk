# AGENTS.md — PadStack Dev

## Scope and architecture

- This repo contains the public UI (`docs/nginx/`), Go control plane (`control/`), and scripted Proxmox infrastructure/config (`proxmox/`). SysON and PCBJam source lives outside this repo on `opencode` at `/root/SysON` and `/root/PCBJam`.
- Read `proxmox/README.md` and `docs/nginx/README.md` before changing infrastructure.
- Public traffic: browser -> `emailserver` MIAB nginx (TLS/ACME, no Basic Auth) -> WireGuard `10.210.55.1`↔`10.210.55.2` -> LXC 100 nginx (`wyse1`, `192.168.4.200`) -> control LXC 104 (`wyse4`, `192.168.4.204:8081`). Control authenticates per-user sessions and routes to PCBJam LXC 102 (`wyse1`, `192.168.4.202:3048`), project-isolated SysON runtimes LXC 101 (`wyse2`, `192.168.4.201:8100-8104`), and isolated Pi workers LXC 103 (`wyse3`, `192.168.4.203:8200-8204`).
- LXC 100 nginx strips `/syson/`, `/pcbjam/`, `/pi/` prefixes and forwards `/api/` to control; control strips app prefixes again and clears/sets trusted identity and worker-token headers. Keep `absolute_redirect off`; mapped WebSocket headers are needed on both nginx layers.
- Tailscale Serve `/syson` and `/pcbjam` on `opencode` are retired (404 intentional). Do not reintroduce Tailscale for dev apps. Existing Samba LXC 109 on PROXMOX is only touched by additive `MediaPool/padstack-dev` dataset/share/mount via `samba-padstack.sh`; never edit personal shares/files.
- Nix manages runtime dependencies in LXCs 100/101/102/103. LXC 100 uses Nix nginx/wireguard; PCBJam uses Nix/Node/Caddy; Pi uses locked Nix Pi 1.12.0/pi-web 0.15.9 patch (never restore `npx ...@latest`). Control is a static Go binary in LXC 104. Python stdlib services handle SysON/Pi brokers and model sync.
- Project storage is canonical encrypted SMB3 tree on `PROXMOX:/MediaPool/padstack-dev` (100 GiB quota), mounted root-only on wyse1–4 at `/var/lib/padstack/smb/projects` and bind-mounted into containers. Never create independently writable local project copies or add local fallback writes during SMB outages.

## Operations (run from `opencode` as root)

- Scripts SSH to `wyse1`–`wyse4`, `proxmox`, `emailserver`. They copy the SSH key to a temporary mode-600 file; tries `~/.ssh/id_ed25519` then `/etc/ssh/wyse-keys/id_ed25519`; override `SSH_KEY_SOURCE`.
- From `/root/padstack_dev/proxmox`:
  - `./all.sh status`
  - `./all.sh setup` (idempotent; order: Samba → control 104 → SysON 101 → PCBJam 102 → Pi 103 → nginx 100 → emailserver)
  - `./all.sh recreate --yes` recreates 104,101,102,103,100 while preserving host/SMB data (only with explicit approval)
  - `./samba-padstack.sh setup|status` (additive; no teardown)
  - `./control-104.sh|syson-101.sh|pcbjam-102.sh|pi-103.sh|nginx-100.sh {setup|status|teardown|recreate} [--yes]`
  - `./emailserver-vhost.sh {deploy|status}`
  - `./pi-103.sh set-key` updates the real OpenCode Go key and restarts the credential broker/legacy Pi.
- Do not run destructive `teardown`/`recreate --yes` unless user asks; they destroy container root disks, though SMB projects and host persistent data directories are preserved. SysON first project DB startup took ~90s; legacy SysON ~30s.
- Defaults in `proxmox/config.env` (env-overridable). Fixed IPs `.200/.201/.202/.203/.204` stay reserved/free. Default ports and mount/resource settings are documented in `proxmox/README.md`.
- Persistent data dirs: `wyse2:/var/lib/padstack/syson-101` → `/var/lib/syson` (PostgreSQL + broker state/envs + legacy syson.env); `wyse4:/var/lib/padstack/control-104` → `/var/lib/padstack/state` (SQLite + syson-sync state); `wyse3:/var/lib/padstack/pi-103` → `/var/lib/pi` (legacy Pi); `wyse3:/var/lib/padstack/pi-103-workers` → `/var/lib/pi-workers` (worker homes/tokens/state). Do not delete without explicit user approval.
- Secrets live only in `/var/lib/padstack-proxmox/` (mode 600): `control-104.secrets`, `miab-admin-padstack.credentials`, `pi-103-opencode-api-key`, `nginx-100-wg.key`, `samba-padstack-dev.credentials`. Never commit or print them. Initial admin password is in `control-104.secrets`.
- Edit source configs in `proxmox/nginx/` and deploy via scripts; dashboard changes deploy with `./nginx-100.sh setup`; public vhost changes with `./emailserver-vhost.sh deploy`. Live emailserver custom vhost `/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf` has no Basic Auth; control-plane sessions protect `/api/`, `/syson/`, `/pcbjam/`, `/pi/`.

## MIAB constraints and email

- Never edit MIAB-managed `/etc/nginx/conf.d/local.conf` or `ssl.conf`. Verify SHA256: `local.conf` `2554fd3b18e48cd16488e112e0efccf5dcadad7d0d4739a35f50b9fabcb07072`, `ssl.conf` `90e6168feffb52137644711e047897b062d6acb46961d6670be99dc083955f7b`.
- Emailserver nginx 1.18; `zz-` vhost sorts after `local.conf`. Keep ACME HTTP-01 port 80 unauthenticated. Use `certbot renew --dry-run --no-random-sleep-on-renew`.
- OTP mail uses MIAB mailbox `padstack-dev@padstack.co.uk` (service account) over submission 587 STARTTLS. `admin@padstack.co.uk` is a MIAB alias forwarded to the existing MIAB admin and has permitted sender `padstack-dev@padstack.co.uk`; never attempt to create `admin@` as a mailbox. Do not disrupt existing mailboxes/aliases.
- After email changes run `nginx -t`, verify MIAB services/sites/mail listeners, managed hashes, and certbot dry-run.

## Control, apps, and tests

- Control DB uses single SQLite connection; users/passwords Argon2id, OTP HMAC-hashed/expiring/rate-limited, opaque cookie sessions, CSRF JSON header + Origin checks. Project membership owners/editors; admins do not bypass private project ACLs. Archive retention metadata is 7 days; no automatic purge/backup job exists.
- PCBJam backend lives in `/root/PCBJam/web/backend` (TS/Fastify) and `deploy/selfhost` installer; requires signed `X-PadStack-Identity` JWT from control, uses CAS revisions and rejects paths/symlink escapes. The frontend is remote-API mode, no browser IDB project fallback.
- SysON broker state/envs are in persistent `/var/lib/syson`; each active project has separate DB/role and `syson-project@<uuid>` on port 8100–8104. Control calls broker on app proxy to recover stopped runtimes after reboot/recreate. Legacy SysON on 8080 is not public-routed.
- Pi workers: broker on 8193, ports 8200–8204; unique locked account + bwrap mounts only `/workspace` and `/home/pi`; access token injected by launcher env (never process args). `opencode-broker` loopback 8194 injects real key. `pi-web` patch requires token for HTTP/WS and confines to `/workspace`. `pi/worker/broker.py` repairs home ownership without following symlinks after recreate.
- Model sync: `proxmox/syson/sync/syson_sync.py` on control polls active projects, uses SysON explorer/textual GraphQL to sync `Model/*.sysml`, stores durable baselines/conflicts under control state. Conflict resolution UI in dashboard. Diagrams stay in SysON DB.
- No CI. Verify with `./all.sh status`, public unauthenticated curl checks, headless browser flows (registration/OTP, admin allowlist, project CRUD/archive/restore, membership revocation, PCBJam save/conflict, SysON sync/conflict, Pi workspace/no external requests), and full container recreate persistence. Run Go tests, Python broker/sync tests, PCBJam backend tests, and `proxmox/pi/check-pi-web.sh` on `opencode` (Wyse oxlint/oxfmt SIGILL; containers run portable build/typecheck/Node tests). First PCBJam build mirrors ~792 MB CDN; LXC 102 disk is 24 GiB.

## Git and Nix quirks

- Repo uses Git SHA-256 object format; do not reinitialize as SHA-1. Nix flake commands against this git repo can fail with SHA-1 hash-length confusion; use `path:/root/padstack_dev#...` or a non-git copy. `proxmox/flake.lock` pins LXC 100 runtime; `proxmox/pi/flake.lock` pins Pi runtime (including bubblewrap). SysON/PCBJam use their own flakes.
