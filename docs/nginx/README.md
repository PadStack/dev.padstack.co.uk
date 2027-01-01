# PadStack Dev — `dev.padstack.co.uk`

Public TLS entrypoint, PadStack-branded login/dashboard/admin UI, per-user
project authentication, and proxying to isolated application workspaces.
Container lifecycle and persistent storage are documented in
[`proxmox/README.md`](../../proxmox/README.md).

## Architecture

```text
Internet browser (no Tailscale client required)
   │  HTTPS 443 (IPv4 + IPv6)
   ▼
emailserver nginx (MIAB host)
   │  TLS termination (Let's Encrypt), ACME HTTP-01 unauthenticated
   │  Public vhost has NO Basic Auth
   │  proxy_pass http://10.210.55.2:80
   │  WireGuard wg0: 10.210.55.1/30 <-> 10.210.55.2/30, UDP 51820
   ▼
LXC 100 nginx (wyse1, 192.168.4.200, Nix nginx 1.30.9)
   ├── /             PadStack dashboard/login/admin static pages
   ├── /api/         control plane API (session auth)
   ├── /syson/       control proxy -> selected project isolated SysON runtime
   ├── /pcbjam/      control proxy -> PCBJam Caddy + signed project identity
   └── /pi/          control proxy -> authenticated per-user Pi worker
                          │
                          ▼
               Control plane LXC 104 (wyse4, 192.168.4.204:8081)
               users, OTP, sessions, admin, projects, memberships,
               app routing, runtime brokers, SysML sync status/conflicts
```

- MIAB's nginx remains public listener/TLS terminator; only
  `dev.padstack.co.uk` matches the custom vhost. MIAB-managed
  `local.conf`/`ssl.conf` are never edited.
- LXC 100 forwards `/api/`, `/syson/`, `/pcbjam/`, `/pi/` unchanged to
  control; control strips the app prefixes before proxying to the app/broker
  upstream. Both nginx layers map WebSocket upgrade headers. Keep
  `absolute_redirect off`.
- Cross-origin isolation: LXC 100 sends `Cross-Origin-Opener-Policy:
  same-origin` and `Cross-Origin-Embedder-Policy: require-corp` on the
  dashboard (`/`), `/syson/`, and `/pi/` (hiding any upstream duplicates on
  the app proxies) so the embedded PCBJam iframe can use `SharedArrayBuffer`.
  LXC 100 and control must leave `/pcbjam/` COOP/COEP responses authoritative
  from PCBJam Caddy, preserving the deliberately headerless
  `/pcbjam/recover` airlock.
- No Tailscale is used for dev apps. Old `opencode` SysON/PCBJam services and
  Tailscale routes remain retired; old local data was not migrated.

## Current deployment reference

| Item | Value |
| --- | --- |
| Public domain | `dev.padstack.co.uk` |
| Public IPv4 / IPv6 | `109.237.27.210` / `2a01:7e00::f03c:95ff:fe9d:4dc6` |
| MIAB primary hostname | `box.thebellchambers.uk` |
| MIAB managed nginx files | `/etc/nginx/conf.d/local.conf`, `/etc/nginx/conf.d/ssl.conf` (never edit) |
| Custom emailserver vhost | `/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf` |
| MIAB ACME webroot | `/home/user-data/ssl/lets_encrypt/webroot` |
| Dedicated cert | `/etc/letsencrypt/live/dev.padstack.co.uk/` (`certbot.timer`) |
| Public auth | Per-user control session cookie (`__Host-padstack_session`) |
| Legacy Basic Auth htpasswd | `/etc/nginx/.htpasswd-dev-padstack` remains unused; preserve but do not re-enable |
| nginx LXC | 100, `wyse1`, LAN `192.168.4.200/22`, WireGuard `10.210.55.2/30` |
| SysON LXC | 101, `wyse2`, `192.168.4.201/22`, persistent `/var/lib/padstack/syson-101` |
| PCBJam LXC | 102, `wyse1`, `192.168.4.202/22`, SMB project mount `/var/lib/pcbjam/projects` |
| Pi LXC | 103, `wyse3`, `192.168.4.203/22`, persistent Pi/worker mounts |
| Control LXC | 104, `wyse4`, `192.168.4.204/22`, port `8081` |
| Shared Samba LXC | existing 109 on `PROXMOX`, `192.168.4.14`; dedicated share `padstack-dev` |
| Canonical projects | `/MediaPool/padstack-dev/projects/<project-uuid>/` |
| Dashboard/UI source | `docs/nginx/{index,login,admin,401}.html`, `docs/nginx/assets/` |
| Control source | `/root/padstack_dev/control/` |
| Proxmox lifecycle | `proxmox/*.sh` |

## Identity and registration

- Initial administrator: `admin@padstack.co.uk`. Bootstrap password is generated
  once into root-only `/var/lib/padstack-proxmox/control-104.secrets`; it is not
  in Git. Rotate via the normal account flow/maintenance as needed.
- Allowed registration domains default to exact `padstack.co.uk` and
  `thebellchambers.co.uk`; no implicit subdomain matching. Individual email
  exceptions are managed in `/admin.html`.
- Registration is default-deny. Requests for unapproved addresses get the same
  generic `202` as accepted requests and no email is sent.
- OTP mail is sent through MIAB SMTP submission (`box.thebellchambers.uk:587`,
  STARTTLS) using mailbox `padstack-dev@padstack.co.uk`. `admin@padstack.co.uk`
  is an existing-admin-forwarded alias with permitted sender
  `padstack-dev@padstack.co.uk`; MIAB rejects `admin@` as a direct mailbox.
  The service password is stored only at
  `/var/lib/padstack-proxmox/miab-admin-padstack.credentials` (mode `600`).
- Passwords use Argon2id; verification/reset OTPs are six-digit, HMAC-hashed,
  expire, are single-use, attempt-limited, and send-rate-limited.
- Sessions are opaque 256-bit tokens stored hashed in SQLite; cookies are
  `HttpOnly`, `SameSite=Lax`, `Secure`, `Path=/`, absolute expiry. Mutating
  APIs require `Content-Type: application/json`, `X-PadStack-JSON: 1`, and an
  allowed exact `Origin`. Logout/suspension/reset revoke sessions.
- Admin UI manages allowed domains/emails and user status/admin role. Owners
  share projects with existing active users by email; roles are owner/editor.
  Admins do not automatically gain access to private projects.
- `proxmox/pi/check-pi-web.sh` runs the full upstream Pi Web check on
  `opencode`; Wyse 5070 `oxlint`/`oxfmt` binaries SIGILL, so containers run the
  portable build/typecheck/Node tests.

## Projects and application workspaces

After login, the sidebar lists projects the user belongs to. Creating a project
creates an immutable UUID directory on SMB with `KiCad/`, `Model/`, `Assets/`,
`README.md`, and an initial `.kicad_pro`. Rename changes metadata only.
Archive stops runtimes/clears selections and records a seven-day purge
retention date; restore is explicit. No automatic deletion or backup job runs.

Selecting a project prepares isolated contexts and routes all apps on the same
origin through control:

- **PCBJam:** `/pcbjam/padstack/projects/<uuid>/` loads the remote-API editor;
  `pcbjam-backend` serves/updates `<uuid>/KiCad`. Control mints a short-lived
  HS256 JWT (`X-PadStack-Identity`) with user, project, role. Backend checks
  every request, stable revisions, atomic writes, `409` conflicts, path/symlink
  containment, and external-edit detection (e.g. Pi changes). Browser-local
  IndexedDB project fallback is disabled.
- **SysON:** deep-links to `/syson/projects/<native-sys-on-id>/edit`. Each
  project has a separate PostgreSQL database/role and on-demand runtime on
  `192.168.4.201:8100-8104`; only members of that project can route to it.
  Runtime databases, broker port/native-project map, and credentials persist
  under `/var/lib/padstack/syson-101`. The legacy `syson.service` on `8080`
  remains installed but is not used by public routing.
- **Pi:** `/pi/` proxies to one isolated worker per user. Each worker sees only
  its selected project at `/workspace` and its private persistent `/home/pi`;
  other projects and user homes are masked by bwrap. The real OpenCode Go key
  stays outside sandboxes; a loopback broker at `127.0.0.1:8194` injects it
  after validating a per-worker token. Up to five workers (`8200:8204`) exist.
- **Two-way model sync:** `Model/*.sysml` files synchronize with SysON textual
  documents via SysON snapshots and `saveTextualDraft`. Local-only changes
  import; remote-only changes export atomically; same-file changes preserve
  local/remote/base conflict copies and pause that project. Sidebar/dialog
  shows Pending/Synced/Conflict/Error and offers Keep local, Keep SysON, or
  Save merged text. Diagrams/representations stay in SysON PostgreSQL.

Existing model sync state is under
`wyse4:/var/lib/padstack/control-104/state/syson-sync/<project-uuid>/`. SMB is
primary storage, not a backup. No Hetzner/offsite backup is configured yet.

## Replication

```bash
cd /root/padstack_dev/proxmox
./all.sh setup       # Samba -> control -> SysON -> PCBJam -> Pi -> nginx -> emailserver
./all.sh status
```

The full setup is idempotent. `samba-padstack.sh setup` creates only the new
ZFS dataset/share/mount and encrypted CIFS mounts; no personal share is edited
and it has no teardown command. See [`proxmox/README.md`](../../proxmox/README.md)
for individual lifecycle commands.

### Emailserver: Let's Encrypt certificate

MIAB installs `certbot`, separate from MIAB's `/home/user-data/ssl/lets_encrypt`:

```bash
ssh emailserver
mkdir -p /home/user-data/ssl/lets_encrypt/webroot
certbot certonly --webroot \
  -w /home/user-data/ssl/lets_encrypt/webroot \
  -d dev.padstack.co.uk \
  --non-interactive --agree-tos --register-unsafely-without-email \
  --deploy-hook "systemctl reload nginx"
certbot certificates
systemctl is-active certbot.timer
certbot renew --dry-run --no-random-sleep-on-renew
```

### Emailserver: public vhost

```bash
cd /root/padstack_dev/proxmox
./emailserver-vhost.sh deploy
./emailserver-vhost.sh status
```

Installs `/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf`, backs up the previous
custom vhost, tests/reloads nginx, and verifies MIAB hashes/public login/session
enforcement. It does not touch `local.conf` or `ssl.conf`.

### Dashboard and app proxying (LXC 100)

`nginx-100.sh` deploys `index.html`, `login.html`, `admin.html`, and `assets/`
to `/var/www/dev.padstack.co.uk/`, plus Nix nginx/WireGuard config and WireGuard
peer sync. Public/static pages are served directly; `/api/`, `/syson/`,
`/pcbjam/`, and `/pi/` go to control LXC 104 `192.168.4.204:8081`. nginx clears
client-supplied identity/worker headers before proxying. Static dashboard,
`/syson/`, and `/pi/` responses carry COOP/COEP for cross-origin isolation;
`/pcbjam/` inherits PCBJam Caddy's headers unchanged.

## Verification

Unauthenticated public checks:

```bash
# Public login/dashboard; no Basic Auth challenge
curl -sSI https://dev.padstack.co.uk/login.html | grep -iE '^(HTTP/|www-authenticate:)'

# Cross-origin isolation headers on dashboard and embedded app routes
for p in / /login.html /syson/ /pi/; do
  curl -sS -D - -o /dev/null --max-time 20 "https://dev.padstack.co.uk$p" \
    | grep -iE '^(HTTP/|cross-origin-(opener|embedder)-policy:)'
done

# Session-protected API/apps return 401 JSON
for p in /api/workspace /syson/ /pcbjam/ /pi/; do
  curl -sS -o /dev/null -w "%{http_code} $p\n" --max-time 20 "https://dev.padstack.co.uk$p"
done

# HTTP redirect / ACME
curl -sSI http://dev.padstack.co.uk/ | grep -Ei '^(HTTP/|location:)'

# Certificate
echo | openssl s_client -connect dev.padstack.co.uk:443 \
  -servername dev.padstack.co.uk 2>/dev/null \
  | openssl x509 -noout -subject -issuer -ext subjectAltName -dates
```

For authenticated API/UI checks, sign in at `https://dev.padstack.co.uk/login.html`
with the admin password from `/var/lib/padstack-proxmox/control-104.secrets` on
`opencode`. Browser checks should cover:

- Unauthenticated dashboard redirects to `/login.html`; apps/API deny.
- Registration/OTP verification through real MIAB mail; private project API
  and PCBJam API deny non-members; owner can share/revoke existing accounts.
- Registration/verification, admin allowlist add/remove, project create/rename/
  archive/restore, and membership controls.
- Dashboard and the embedded PCBJam iframe both report
  `crossOriginIsolated === true`; `SharedArrayBuffer` is available and the
  editor boots without the shared-memory warning. `/pcbjam/` keeps Caddy's
  single COOP/COEP headers and direct top-level `/pcbjam/recover` is headerless.
- PCBJam lists a project, saves a KiCad file, keeps stable revisions, returns
  `409` on stale saves, and detects external edits.
- SysON selected project opens separate native runtime; WebSocket stays same
  origin; model local/remote edits sync; simultaneous same-file edits show
  conflict and resolve.
- SysON and Pi iframes still load under the COI dashboard and their WebSocket
  connections work.
- Pi `/pi/` WebSocket/API require worker token through control, show only
  selected project at `/workspace`, do not expose external URLs, and stop when
  membership is revoked.
- Known edge: direct top-level `/pcbjam/recover` remains headerless and works,
  but embedded iframe navigation to `/pcbjam/recover` is expected to be
  blocked once the dashboard is COI; follow up with a dashboard/top-level
  recovery flow.
- No browser page errors or requests outside `dev.padstack.co.uk`.
- Persistence across full `pi-103.sh`, `syson-101.sh`, and `control-104.sh`
  recreate/reboot (sessions/workspaces, native SysON project, admin session).

Container/MIAB checks:

```bash
cd /root/padstack_dev/proxmox
./all.sh status
ssh emailserver 'bash -s' <<'EOF'
nginx -t
systemctl is-active nginx mailinabox postfix dovecot nsd wg-quick@wg0 ufw certbot.timer
sha256sum /etc/nginx/conf.d/local.conf /etc/nginx/conf.d/ssl.conf
for u in https://box.thebellchambers.uk/admin/ https://thebellchambers.uk/ https://padstack.co.uk/ https://www.padstack.co.uk/ https://differentialengineering.co.uk/; do
  curl -sk -o /dev/null -w '%{http_code} %{url_effective}\n' --max-time 10 "$u"
done
timeout 90 certbot renew --dry-run --no-random-sleep-on-renew 2>&1 | tail -n 8
EOF
```

## Troubleshooting

### Login/401 loop

Check control service/health, that `PADSTACK_ORIGINS=https://dev.padstack.co.uk`
and Secure cookies are correct, and system clock. `curl` without a session must
see `401` for `/api/workspace`; `/login.html` must be `200`. Use browser devtools
to confirm `__Host-padstack_session` is sent to same-origin API/app requests.

### Project selection fails or app returns 502

`./all.sh status` should show brokers active. `./syson-101.sh status` must show
`syson-broker=active`; `./pi-103.sh status` must show brokers active and worker
broker health. Check `journalctl -u padstack-control`, `syson-broker`,
`padstack-pi-worker-broker`, and the relevant upstream systemd journal.

### Model sync conflict/error

GET `/api/projects/<uuid>/sync` (with session) reports state/message. Conflict
copies are under
`wyse4:/var/lib/padstack/control-104/state/syson-sync/<uuid>/conflicts/`.
Resolve from the project dialog. Check `journalctl -u syson-sync` and confirm
the project SysON runtime is active/reachable; a first startup can take ~90s.

### Pi loads but cannot send to a model

Verify both Pi brokers and OpenCode key: `./pi-103.sh status`; update key with
`./pi-103.sh set-key`; check worker token config only exists in persistent
`/var/lib/pi-workers`, never in Git. pi-web returns 401/502 if the worker token
or runtime is unavailable.

### WireGuard / ACME failures

`./nginx-100.sh status` prints wg peer handshake; `./nginx-100.sh setup` syncs
peer key. Keep port 80 ACME location unauthenticated; check certbot dry-run and
`/home/user-data/ssl/lets_encrypt/webroot`.
