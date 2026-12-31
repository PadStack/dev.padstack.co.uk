# PadStack Dev Proxmox containers

Reproducible, scripted Proxmox LXC deployment for PadStack Dev: per-user
registration/login, private projects, isolated SysON project runtimes, a
writable PCBJam backend, isolated Pi workers, and two-way SysML file sync.
All commands run on `opencode` as root and SSH to `wyse1`–`wyse4`,
`proxmox`, and `emailserver`.

## Container and storage inventory

| VMID | Host | Hostname | LAN address | Purpose |
| --- | --- | --- | --- | --- |
| 100 | wyse1 | nginx | `192.168.4.200` | WireGuard endpoint + nginx reverse proxy/static dashboard |
| 101 | wyse2 | syson | `192.168.4.201` | SysON legacy service + project runtime broker + PostgreSQL |
| 102 | wyse1 | pcbjam | `192.168.4.202` | PCBJam Caddy/static editor + authenticated writable backend |
| 103 | wyse3 | pi | `192.168.4.203` | Legacy Pi 8192 + isolated Pi worker broker 8193 + OpenCode broker |
| 104 | wyse4 | padstack-control | `192.168.4.204` | Users, sessions, admin, projects, app proxy, model sync |
| 109 | PROXMOX | SAMBA | `192.168.4.14` | Existing Samba LXC; additive `padstack-dev` share only |

Ports: control `8081`; SysON legacy `8080`; isolated SysON runtimes
`8100:8104`; SysON broker `8195`; PCBJam `3048` (Caddy loopback `3060`
backend); legacy Pi `8192`; Pi worker broker `8193`; Pi workers
`8200:8204`; per-worker OpenCode broker `127.0.0.1:8194` inside LXC 103;
WireGuard UDP `51820`.

Traffic flow:

```text
browser -> emailserver nginx TLS/ACME (no Basic Auth)
        -> WireGuard 10.210.55.1 <-> 10.210.55.2
        -> LXC 100 nginx (/ static dashboard, /api/, /syson/, /pcbjam/, /pi/)
        -> control LXC 104 (session check + app routing)
             -> PCBJam backend 192.168.4.202:3048 (signed project identity)
             -> project SysON runtime 192.168.4.201:8100-8104
             -> user Pi worker 192.168.4.203:8200-8204 (per-user token)
```

## Persistent data (outside container root disks)

| Where | Persistent directory | Mounted inside | Purpose |
| --- | --- | --- | --- |
| PROXMOX ZFS | `MediaPool/padstack-dev` (100 GiB quota) | LXC 109 `/srv/padstack-dev` | Canonical SMB projects |
| wyse1–wyse4 | `/var/lib/padstack/smb/projects` | container-specific | Encrypted SMB3 CIFS mounts |
| wyse2 | `/var/lib/padstack/syson-101` | LXC 101 `/var/lib/syson` | PostgreSQL cluster, broker state, instance envs, legacy credential |
| wyse4 | `/var/lib/padstack/control-104` | LXC 104 `/var/lib/padstack/state` | Control SQLite DB + sync state/conflicts |
| wyse3 | `/var/lib/padstack/pi-103` | LXC 103 `/var/lib/pi` | Legacy Pi sessions/settings |
| wyse3 | `/var/lib/padstack/pi-103-workers` | LXC 103 `/var/lib/pi-workers` | Per-user worker homes, tokens, broker port map |

Project storage is one canonical SMB tree, not replicated local copies.
`/MediaPool/padstack-dev/projects/<project-uuid>/` contains `KiCad/`, `Model/`,
`Assets/`, and `README.md`. The Samba setup changes only the new dataset,
bind mount, and `[padstack-dev]` share; existing personal shares are untouched.
SMB credentials live root-only in `/var/lib/padstack-proxmox/samba-padstack-dev.credentials`.

`teardown` and `recreate` preserve all host data directories and SMB projects.
Only destroy a host data directory deliberately after an explicit retention
decision. There are no backup jobs yet.

## Repository files

```text
proxmox/
├── config.env                 # hosts, VMIDs, IPs, resources, versions, paths
├── lib.sh                     # SSH/pct/Nix helpers + shared deployment secrets
├── all.sh                     # orchestration
├── samba-padstack.sh          # additive Samba dataset/share/mounts; no teardown
├── control-104.sh             # control LXC, SQLite state, sync service
├── control/padstack-control.service
├── syson-101.sh               # SysON LXC, persistent data, broker setup
├── syson/broker/              # isolated project runtime broker/units/tests
├── syson/sync/                # two-way Model/*.sysml synchronizer
├── pcbjam-102.sh              # PCBJam build + SMB mount + backend setup
├── pi-103.sh                  # Pi legacy + workers + brokers + persistence
├── pi/check-pi-web.sh         # full upstream pi-web check on opencode
├── pi/worker/                 # bwrap per-user worker broker/launcher/tests
├── pi/api-broker/             # OpenCode key-injecting per-user loopback proxy
├── nginx-100.sh               # LXC 100 nginx/WireGuard/dashboard deploy/status
├── nginx/                     # nginx templates
└── emailserver-vhost.sh       # public TLS vhost deploy/status; MIAB untouched
```

The control-plane Go source is in `../control/`; PCBJam backend/frontend
changes are in `/root/PCBJam` (`web/backend`, `deploy/selfhost`).

## Commands

```bash
cd /root/padstack_dev/proxmox

./all.sh status
./all.sh setup                 # idempotent full deployment
./samba-padstack.sh setup|status
./control-104.sh setup|status|teardown|recreate [--yes]
./syson-101.sh setup|status|teardown|recreate [--yes]
./pcbjam-102.sh setup|status|teardown|recreate [--yes]
./pi-103.sh setup|status|set-key|teardown|recreate [--yes]
./nginx-100.sh setup|status|teardown|recreate [--yes]
./emailserver-vhost.sh deploy|status
```

`all.sh setup` order: Samba storage -> control 104 -> SysON 101 -> PCBJam 102 ->
Pi 103 -> nginx 100 -> emailserver vhost. `all.sh recreate` destroys/recreates
the five PadStack LXCs while preserving host/SMB data. Do not run
`teardown`/`recreate --yes` without explicit approval. SysON takes ~30s for
the legacy service on boot; a first-ever isolated project database
initialization took ~90s.

Tests and checks:

```bash
(cd /root/padstack_dev/control && nix shell nixpkgs#go -c bash -lc 'gofmt -w . && go test ./... && go vet ./...')
(cd /root/padstack_dev/proxmox/pi/worker && python3 -m unittest discover -s tests -v)
(cd /root/padstack_dev/proxmox/pi/api-broker && python3 -m unittest -v test_opencode_broker.py)
(cd /root/PCBJam && nix develop -c bash -lc 'pnpm --dir web/backend test && pnpm --dir web/backend typecheck')
./pi/check-pi-web.sh           # full upstream pi-web suite; on Wyse native oxlint/oxfmt SIGILL
```

## Secrets (outside Git, mode 600 unless noted)

- `/var/lib/padstack-proxmox/control-104.secrets`: admin bootstrap password,
  OTP HMAC secret, PCBJam identity signing secret, internal broker agent token.
  Created once; recreated services read the same file.
- `/var/lib/padstack-proxmox/miab-admin-padstack.credentials`: MIAB service
  mailbox `padstack-dev@padstack.co.uk`, sender alias `admin@padstack.co.uk`.
- `/var/lib/padstack-proxmox/pi-103-opencode-api-key`: real OpenCode Go key.
  Workers never receive it; the loopback broker injects it.
- `/var/lib/padstack-proxmox/samba-padstack-dev.credentials` (mode 600) +
  `/etc/padstack/smb.credentials` on each Wyse host.
- WireGuard key `/var/lib/padstack-proxmox/nginx-100-wg.key`.

The initial admin is `admin@padstack.co.uk`; its password is in the control
secrets file, not in Git. Allowed registration domains default to exact
`padstack.co.uk` and `thebellchambers.co.uk`; individual emails can be allowed
in the admin UI.

## MIAB constraints

- Never edit MIAB-managed `/etc/nginx/conf.d/local.conf` or `ssl.conf`.
  Expected SHA256:
  - `local.conf`: `2554fd3b18e48cd16488e112e0efccf5dcadad7d0d4739a35f50b9fabcb07072`
  - `ssl.conf`: `90e6168feffb52137644711e047897b062d6acb46961d6670be99dc083955f7b`
- Emailserver nginx 1.18; custom `zz-dev-padstack-co.uk.conf` sorts after
  `local.conf` so MIAB remains default server.
- Public vhost has no Basic Auth. The control plane enforces per-user sessions
  on all application/API paths; login/dashboard/admin assets are public.
- SMTP submission uses `box.thebellchambers.uk:587` STARTTLS with mailbox
  `padstack-dev@padstack.co.uk`; `admin@padstack.co.uk` is an admin-forwarded
  alias with permitted sender `padstack-dev@padstack.co.uk` for OTP mail.
- Keep ACME HTTP-01 unauthenticated. Verify certbot with:
  `certbot renew --dry-run --no-random-sleep-on-renew`.

## Services and workspace behavior

### Control plane (LXC 104)

Static Go binary, SQLite at `/var/lib/padstack/state/control.db`, project root
`/var/lib/padstack/projects`. API provides registration, OTP verification,
login/reset/logout, admin domains/emails/users, project CRUD/membership/select,
sync status/resolve, and `/api/workspace`. Session cookies are HttpOnly,
SameSite=Lax, Secure; mutating APIs require JSON `Content-Type` and
`X-PadStack-JSON: 1`.

### SysON (LXC 101)

Legacy `syson.service` on `192.168.4.201:8080` is still installed for the old
POC but public routing uses the project broker. `syson-broker` allocates ports
`8100:8104`, separate PostgreSQL database/role per project (non-superuser),
and starts `syson-project@<project-uuid>.service`. Broker state/native project
IDs and per-instance credentials are under persistent `/var/lib/syson`; the
legacy cluster credential is `/var/lib/syson/syson.env`. Project runtimes
reuse healthy active instances; control calls the broker again on demand to
recover runtimes after a LXC reboot/recreate.

### PCBJam (LXC 102)

Caddy serves the remote-API standalone editor at `/pcbjam`; `pcbjam-backend`
serves authenticated filesystem CRUD over `PADSTACK_PROJECTS_ROOT/<uuid>/KiCad`.
Control signs short-lived HS256 identities (`X-PadStack-Identity`) carrying the
selected project and role; backend rejects stale revisions (`409`), path
escapes, and external edits are detected via content reconciliation. Caddy
still serves self-hosted WASM/libraries from `/root/PCBJam/var/selfhost-cdn`
inside the container. `PCBJam` container disk was expanded to 24 GiB because the Nix store
and node dependencies use ~11 GiB.

### Pi (LXC 103)

Legacy `pi-web` on `8192` uses locked Nix Pi 1.12.0 and must not see the project
tree (`InaccessiblePaths=/var/lib/padstack/projects`). Multi-user access uses
`padstack-pi-worker-broker` on `8193` and at most five isolated workers on
`8200:8204`. Each user gets a unique locked Linux account and bwrap namespace:
read-only root, tmpfs over the project/worker roots, only the selected project
at `/workspace`, only that user's persistent `/home/pi`, no SMB credentials.
`start-worker.sh` exports the per-worker access token into the sandbox without
putting secrets in process arguments. Pi Web was patched to require that token
for HTTP/WebSocket and to default/folder-confine to `/workspace`.

`opencode-broker` on `127.0.0.1:8194` validates each worker token and injects
the real OpenCode Go key upstream to `https://opencode.ai/inference/go`, with
per-user request/active limits. Worker homes and token map/allocation state
persist at `wyse3:/var/lib/padstack/pi-103-workers`; the broker recreates
accounts and repairs home ownership (without following symlinks) after LXC
recreation. The real key is updated with `./pi-103.sh set-key`.

### Two-way model sync

`syson-sync.service` runs on control LXC 104 and polls active projects. For
each `Model/*.sysml` file it discovers SysON documents over its explorer
subscription, reads textual snapshots, imports local edits via
`saveTextualDraft`, exports remote edits atomically, and detects rename/delete.
Durable baseline/state is `/var/lib/padstack/state/syson-sync/<project-uuid>/`.
Simultaneous changes produce a conflict and copy `local.sysml`, `remote.sysml`,
and `base.sysml` under that state directory; the project UI shows sync status
and offers Keep local, Keep SysON, or Save merged text. A stalled subscription
has an absolute 30s deadline so it cannot block other projects.

## Known limits

- No backup jobs/offsite copy yet; seven-day archive retention is metadata only.
- Five Pi workers are supported. Five isolated SysON runtimes are provisioned
  by port allocation, but memory sizing was validated with two warm project
  runtimes plus legacy SysON in the 4 GiB LXC; active concurrent SysON load
  should be sized before relying on five warm JVMs.
- SysON sync covers textual SysML; diagrams/representations remain in SysON's
  PostgreSQL database (persistent, but not backed up off-box).
- PCBJam local user library data in `/var/lib/pcbjam` is not persisted outside
  its container; project files on SMB are persistent.
- SMB is mounted with encrypted SMB3 to the existing Samba LXC LAN address;
  Wyse hosts are not Tailscale clients. Public clients need no Tailscale.
