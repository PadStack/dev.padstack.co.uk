# PadStack Dev Proxmox containers

Scripted lifecycle for the four Proxmox LXCs behind `https://dev.padstack.co.uk/`:

```text
Internet browser
   │  HTTPS (Basic Auth)
   ▼
emailserver nginx  (TLS + auth + themed 401)
   │  WireGuard 10.210.55.1 ↔ 10.210.55.2 (UDP 51820)
   ▼
LXC 100 nginx on wyse1 (192.168.4.200, wg 10.210.55.2)
   ├── /          → PadStack Dev dashboard (local static files)
   ├── /syson/    → http://192.168.4.201:8080/  (LXC 101 on wyse2)
   ├── /pcbjam/   → http://192.168.4.202:3048/  (LXC 102 on wyse1)
   └── /pi/       → http://192.168.4.203:8192/  (LXC 103 on wyse3)
```

The old SysON, PostgreSQL, and PCBJam services and the Tailscale Serve `/syson`
and `/pcbjam` routes on the `opencode` LXC are retired. Their files/data were
left in place on `opencode`; nothing was migrated to the new containers.

## Container inventory

| Container | Node | VMID | LAN IP | Resources | Runtime |
|---|---|---|---|---|---|
| `nginx` | `wyse1` | 100 | `192.168.4.200/22` | 2 cores, 1 GB RAM, 4 GB disk | Nix `nginx` 1.30.9 + `wireguard-tools` |
| `syson` | `wyse2` | 101 | `192.168.4.201/22` | 2 cores, 4 GB RAM, 10 GB disk | Nix JDK 21 + PostgreSQL 15 + SysON JAR |
| `pcbjam` | `wyse1` | 102 | `192.168.4.202/22` | 2 cores, 3 GB RAM, 12 GB disk | Nix Caddy + Node/pnpm build |
| `pi` | `wyse3` | 103 | `192.168.4.203/22` | 2 cores, 4 GB RAM, 20 GB disk | Nix Pi 1.12.0 + Node 22/pnpm + pi-web 0.15.9 |

Notes:

- All four containers are unprivileged Ubuntu 24.04 LXCs created from
  `local:vztmpl/ubuntu-24.04-standard_24.04-2_amd64.tar.zst`.
- Nix is installed inside each container (standard multi-user installer) and
  manages the runtime dependencies. Ubuntu apt is used only to bootstrap Nix
  (`curl`, `xz-utils`, `ca-certificates`) on a fresh container.
- SysON, PCBJam, and Pi firewalls only allow their HTTP port from LXC 100
  (`192.168.4.200`). Pi Web uses authenticated WebSockets through both nginx hops.
- LXC 100 has `/dev/net/tun` passed through for WireGuard.
- App LXCs have no Tailscale, no public IP, and no inbound exposure beyond the
  Proxmox LAN/UFW rule from LXC 100.
- Pi runs as a dedicated unprivileged `pi` user. Its sessions/workspaces are on
  `wyse3:/var/lib/padstack/pi-103`, mounted at `/var/lib/pi`, so LXC recreation
  preserves them. No `opencode` repositories or credentials are mounted.
- Pi's Roboto Mono font is bundled into its build; the Web UI makes no Google
  Fonts or other third-party browser requests. Upstream `oxlint`/`oxfmt` binaries
  raise SIGILL on Wyse 5070 CPUs, so run `./pi/check-pi-web.sh` on `opencode`;
  container setup runs the portable build, typecheck, and Node tests.
- The fixed addresses `.200`, `.201`, `.202`, and `.203` must not be assigned by DHCP
  to other devices. Add DHCP reservations/exclusions on the router if needed.
- The emailserver's existing Tailscale daemon is untouched; only the
  `dev.padstack.co.uk` vhost no longer depends on it.

## Files

```
proxmox/
├── config.env             # hosts, VMIDs, IPs, resources, paths (env-overridable)
├── lib.sh                 # SSH/pct/Nix/container helpers
├── flake.nix / flake.lock # pinned Nix runtime for LXC 100 (nginx + wireguard)
├── nginx/
│   ├── nginx.conf
│   ├── dev.padstack.co.uk
│   ├── nginx.service
│   ├── wg-quick@.service
│   └── emailserver-zz-dev-padstack-co.uk.conf
├── nginx-100.sh           # LXC 100 create/recreate/teardown + WireGuard peer sync
├── syson-101.sh           # LXC 101 create/recreate/teardown + SysON/Nix runtime
├── pcbjam-102.sh          # LXC 102 create/recreate/teardown + PCBJam/Nix build
├── pi-103.sh              # LXC 103 lifecycle + key setup + persistent Pi data
├── pi/
│   ├── flake.nix / flake.lock # locked Pi 1.12.0 + Node/tools runtime
│   ├── pi-web-0.15.9-padstack.patch # /pi/ base path + locked Pi executable
│   ├── pi-web.service     # unprivileged, sandboxed pi-web systemd unit
│   └── check-pi-web.sh    # full upstream checks on opencode
├── emailserver-vhost.sh   # deploy/verify emailserver vhost + themed 401 assets
└── all.sh                 # orchestrate setup/status/teardown/recreate
```

`docs/nginx/` contains the dashboard (`index.html`), themed `401.html`, fonts,
and PadStack SVG assets deployed to LXC 100 and the emailserver.

## Prerequisites

Run the scripts from the admin workstation (`opencode`) as root. They use SSH to
`wyse1`, `wyse2`, `wyse3`, and `emailserver`. The scripts try
`/root/.ssh/id_ed25519` then `/etc/ssh/wyse-keys/id_ed25519`; override with
`SSH_KEY_SOURCE=/path/to/key`. A temporary mode-600 copy is used for raw SSH.

The scripts copy the local source/artifacts from:

- `SYSON_REPO` (default `/root/SysON`): required `flake.nix`, `flake.lock`,
  `scripts/setup.sh`, `systemd/`, and `build/syson-application.jar`. If the JAR is
  missing, `syson-101.sh` runs `nix develop -c ./scripts/build.sh` on the admin
  host (requires the existing `/root/SysON/.env` GitHub token; the token is not
  copied into the LXC).
- `PCBJAM_REPO` (default `/root/PCBJam`): source is synced and built inside the
  PCBJam LXC using the repository's Nix flake and `deploy/selfhost/install.sh`
  (CDN assets are fetched/mirrored by the installer; Tailscale setup is skipped
  because Tailscale is not installed in the LXC).

Overrides can be exported before invoking scripts; see `config.env` for all
variables.

## Commands

From `/root/padstack_dev/proxmox`:

```bash
./all.sh status

# First-time / idempotent setup of all containers + emailserver vhost
./all.sh setup

# Individual containers
./nginx-100.sh setup
./nginx-100.sh status
./nginx-100.sh recreate --yes
./nginx-100.sh teardown --yes

./syson-101.sh setup
./syson-101.sh status
./syson-101.sh recreate --yes
./syson-101.sh teardown --yes

./pcbjam-102.sh setup
./pcbjam-102.sh status
./pcbjam-102.sh recreate --yes
./pcbjam-102.sh teardown --yes

./pi-103.sh setup
./pi-103.sh status
./pi-103.sh set-key
./pi-103.sh recreate --yes
./pi-103.sh teardown --yes

# Only update/verify the emailserver nginx vhost + themed 401 assets
./emailserver-vhost.sh deploy
./emailserver-vhost.sh status
```

`setup` is idempotent: it creates a missing LXC, starts a stopped one, reapplies
the provisioning files/services, and verifies the result. `teardown` and
`recreate` prompt unless `--yes` is passed. `all.sh recreate --yes` destroys and
rebuilds LXCs 101, 102, 103, and 100 (SysON DB starts empty) and redeploys the
emailserver vhost. Pi sessions/workspaces and its API key survive recreation.

## WireGuard key state

LXC 100's WireGuard private key is kept outside the repository in:

```text
/var/lib/padstack-proxmox/nginx-100-wg.key   (mode 600)
```

On first setup/recreate the script preserves the key from an existing LXC 100 if
present; otherwise it generates one. It writes `/etc/wireguard/wg0.conf` inside
the LXC, derives the public key with the Nix runtime, and ensures the emailserver
`/etc/wireguard/wg0.conf` `[Peer] PublicKey` matches (backing up the old config
under `/root/wireguard-wg0.conf.bak.*`, applying `wg syncconf`/restart, and
ensuring `51820/udp` is allowed in ufw). Recreating LXC 100 with the stored key
leaves the emailserver peer unchanged.

## OpenCode Go API key

Pi uses its built-in `opencode-go` provider. Configure a separate, revocable
OpenCode Console **service-account** key for a workspace with a Go subscription:

```bash
cd /root/padstack_dev/proxmox
./pi-103.sh set-key
```

The prompt does not echo the key. It is stored outside Git on `opencode` at
`/var/lib/padstack-proxmox/pi-103-opencode-api-key` (mode 600), deployed over
stdin to `/etc/padstack/pi/opencode.env` in the LXC, and loaded by systemd.
Alternatively set `OPENCODE_API_KEY` in the environment for one `setup` run.
Never put the key in `config.env`, Git, shell command arguments, or logs.

The initial model is `opencode-go/kimi-k3.1-pro`; the Web UI can switch between
available Go models. `PI_DEFAULT_MODEL` changes the initial default only when
creating a new `settings.json`; existing user choices are preserved.

## Emailserver Basic Auth prerequisite

`emailserver-vhost.sh` preserves the existing credential file:

```text
/etc/nginx/.htpasswd-dev-padstack  (640 root:www-data)
```

It does not create or print credentials. If the file is missing on a fresh
emailserver, create it first with `openssl passwd -apr1` (see
`docs/nginx/README.md`). The script deploys the vhost, installs the themed 401
page/assets, runs `nginx -t`, and reloads nginx. MIAB-managed
`local.conf`/`ssl.conf` are not touched.

## Data and cutover behavior

- **No data migration is performed.** LXC 101 starts with an empty SysON
  PostgreSQL database (`{"data":{"viewer":{"projects":{"edges":[]}}}}`).
- PCBJam is static/client-side; browser IndexedDB projects stay in each browser.
- Pi starts with an empty `/var/lib/pi/workspaces`. Sessions and workspaces are
  kept on `wyse3:/var/lib/padstack/pi-103`, not in the disposable root filesystem.
  Pi teardown/recreation preserves that directory; no host repositories are mounted.
- Old `opencode` services (`syson`, `syson-postgres`, `pcbjam`) are disabled and
  stopped; their data directories remain untouched on `opencode`.
- Old Tailscale Serve paths `/syson` and `/pcbjam` were removed from `opencode`.
  The root `/`, `/editor`, and `:8443` routes were left intact.

## Verification checklist

```bash
cd /root/padstack_dev/proxmox
./all.sh status

# Public endpoint (Basic Auth)
curl -sSI https://dev.padstack.co.uk/ | grep -iE '^(HTTP/|www-authenticate:)'
read -rsp 'Basic Auth password: ' PW; echo
for p in / /syson/ /pcbjam/ /pi/ /pi/api/sessions /syson/favicon.png; do
  curl -sS -u "padstack:$PW" -o /dev/null -w "%{http_code} $p\n" "https://dev.padstack.co.uk$p"
done
curl -sS -u "padstack:$PW" -X POST https://dev.padstack.co.uk/syson/api/graphql \
  -H 'Content-Type: application/json' \
  --data '{"query":"{ viewer { projects { edges { node { id name } } } } }"}'
unset PW
```

Also verify from the emailserver that MIAB is healthy (`nginx -t`,
`local.conf`/`ssl.conf` checksums unchanged, MIAB services active, existing
sites unchanged) and `certbot renew --dry-run --no-random-sleep-on-renew`
succeeds.

## Troubleshooting

- **`check_ip_free` fails**: another device answers on `.200/.201/.202/.203`; pick
  a free fixed address in `config.env`.
- **Nix build fails in a container**: `pct exec VMID -- journalctl -u nix-daemon -n 80`
  and rerun the container's `setup`. The daemon is enabled by the installer.
- **WireGuard handshake fails after LXC 100 recreate**: check
  `/var/lib/padstack-proxmox/nginx-100-wg.key`, rerun
  `./nginx-100.sh setup` (it re-syncs the emailserver peer), then check
  `wg show` on both sides and `ufw status` for `51820/udp`.
- **SysON/PCBJam/Pi 502 via the hub**: verify app LXCs are running with their
  `status` commands and that ufw allows their ports from `192.168.4.200`.
- **Pi UI loads but no model responds**: run `./pi-103.sh set-key`, then inspect
  `ssh wyse3 'pct exec 103 -- journalctl -u pi-web -n 100 --no-pager'`. The key
  must belong to a workspace with an active Go subscription.
- **Pi WebSocket disconnects**: verify both nginx configs forward `Upgrade` and
  the mapped `Connection` header, then run `./emailserver-vhost.sh deploy` and
  `./nginx-100.sh setup`.
- **Pi data after recreation**: check `pct config 103` has
  `mp0: /var/lib/padstack/pi-103,mp=/var/lib/pi`; never delete that host directory
  unless a separate data purge is intended.
- **PCBJam build time/disk**: the first build downloads Nix packages, pnpm
  packages, and the ~792 MB CDN mirror into the 12 GB container.
