# PadStack Dev — `dev.padstack.co.uk`

This documents the public entrypoint and PadStack-branded dashboard for
`https://dev.padstack.co.uk/`, plus how it connects to the scripted Proxmox
containers that run SysON and PCBJam.

Container creation, teardown, and regeneration are documented in
[`proxmox/README.md`](../../proxmox/README.md).

## Architecture

```text
Internet browser (no Tailscale client required)
   │  HTTPS 443 (IPv4 + IPv6), HTTP Basic Auth
   ▼
emailserver nginx (box.thebellchambers.uk, MIAB host)
   │  TLS termination (Let's Encrypt) + auth_basic + themed 401
   │  proxy_pass http://10.210.55.2:80
   │
   │  WireGuard wg0, UDP 51820
   │  emailserver: 10.210.55.1/30
   │  LXC 100:     10.210.55.2/30  (LAN 192.168.4.200 on wyse1)
   ▼
LXC 100 nginx (Nix runtime: nginx 1.30.9)
   ├── /          → /var/www/dev.padstack.co.uk (PadStack Dev dashboard)
   ├── /syson/    → http://192.168.4.201:8080/ (LXC 101 on wyse2, Nix JDK 21 + PostgreSQL 15)
   ├── /pcbjam/   → http://192.168.4.202:3048/ (LXC 102 on wyse1, Nix Caddy + static build)
   └── /pi/       → http://192.168.4.203:8192/ (LXC 103 on wyse3, Nix Pi 1.12.0 + pi-web 0.15.9)
```

- MIAB's nginx remains the public listener and TLS terminator. Only
  `dev.padstack.co.uk` matches the custom vhost.
- Basic Auth is enforced at the emailserver for all HTTPS paths, including Pi's
  HTTP API and WebSocket. Pi Web has no separate built-in authentication.
- ACME HTTP-01 (`/.well-known/acme-challenge/`) stays unauthenticated on port 80
  so certbot renewals work.
- No Tailscale is used for dev apps. The old `opencode` SysON/PCBJam services
  and Tailscale Serve routes were retired; nothing was migrated.

## Current deployment reference

| Item | Value |
| --- | --- |
| Public domain | `dev.padstack.co.uk` |
| Public IPv4 / IPv6 | `109.237.27.210` / `2a01:7e00::f03c:95ff:fe9d:4dc6` |
| MIAB primary hostname | `box.thebellchambers.uk` |
| MIAB managed nginx files | `/etc/nginx/conf.d/local.conf`, `/etc/nginx/conf.d/ssl.conf` (never edited) |
| Custom emailserver vhost | `/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf` |
| MIAB ACME webroot | `/home/user-data/ssl/lets_encrypt/webroot` |
| Dedicated cert | `/etc/letsencrypt/live/dev.padstack.co.uk/` (renew via `certbot.timer`) |
| Basic Auth user | `padstack` (password generated at deployment; not in Git) |
| Basic Auth file | `/etc/nginx/.htpasswd-dev-padstack` (mode `640`, `root:www-data`) |
| Themed 401 page | `/var/www/dev-padstack-auth/401.html`; public assets at `/_padstack-auth/` |
| nginx LXC | VMID 100, `wyse1`, LAN `192.168.4.200/22`, WireGuard `10.210.55.2/30` |
| SysON LXC | VMID 101, `wyse2`, `192.168.4.201/22` |
| PCBJam LXC | VMID 102, `wyse1`, `192.168.4.202/22` |
| Pi LXC | VMID 103, `wyse3`, `192.168.4.203/22`, port `8192` |
| Pi persistent data | `wyse3:/var/lib/padstack/pi-103` → `/var/lib/pi` |
| Dashboard source in repo | `docs/nginx/index.html`, `docs/nginx/401.html`, `docs/nginx/assets/` |
| Proxmox lifecycle scripts | `proxmox/*.sh`, `proxmox/README.md` |

## Replication

The Proxmox containers and their Nix runtimes are created by the scripts in
`proxmox/`:

```bash
cd /root/padstack_dev/proxmox
./all.sh setup
./all.sh status
```

See `proxmox/README.md` for prerequisites, individual container commands, and
`teardown`/`recreate`.

### Pi Agent: runtime and OpenCode Go key

LXC 103 runs `pi-web` as an unprivileged `pi` user with a Nix-locked Pi 1.12.0
backend. The downstream patch in `proxmox/pi/` adds `/pi/` base-path support and
uses the locked executable instead of downloading Pi `@latest` per session.
Sessions and workspaces persist on `wyse3` outside the container root disk.

Configure the separate OpenCode Go service-account key from `opencode`:

```bash
cd /root/padstack_dev/proxmox
./pi-103.sh set-key
./pi-103.sh status
```

The key is never committed. See `proxmox/README.md` for its root-only state
paths. The default model is `opencode-go/kimi-k3.1-pro`; the UI model selector
exposes other available Go models. Agent commands run inside LXC 103 as `pi`,
with only `/var/lib/pi` writable; no `opencode` files or SSH keys are mounted.

### Emailserver: Basic Auth credentials

Create the credential file once on the emailserver (or rotate it later):

```bash
ssh emailserver
PASSWORD="$(openssl rand -base64 48 | tr -dc 'A-Za-z0-9' | head -c 24)"
hash="$(printf '%s\n' "$PASSWORD" | openssl passwd -apr1 -stdin)"
umask 027
printf 'padstack:%s\n' "$hash" > /etc/nginx/.htpasswd-dev-padstack
chown root:www-data /etc/nginx/.htpasswd-dev-padstack
chmod 640 /etc/nginx/.htpasswd-dev-padstack
printf 'Save this Basic Auth password for user padstack: %s\n' "$PASSWORD"
unset PASSWORD hash
```

Only the `apr1` hash is stored; the plaintext is never committed or placed in
the webroot. Rotate by regenerating the file and running
`nginx -t && systemctl reload nginx`.

### Emailserver: Let's Encrypt certificate

MIAB installs `certbot`; its default `/etc/letsencrypt` state is separate from
MIAB's `/home/user-data/ssl/lets_encrypt`. Issue the dedicated certificate once:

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

### Emailserver: deploy vhost + themed 401 assets

From `opencode`:

```bash
cd /root/padstack_dev/proxmox
./emailserver-vhost.sh deploy
./emailserver-vhost.sh status
```

This installs `proxmox/nginx/emailserver-zz-dev-padstack-co.uk.conf` to
`/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf`, copies `401.html` and assets to
`/var/www/dev-padstack-auth`, backs up any previous vhost, runs `nginx -t`, and
reloads nginx. It requires `/etc/nginx/.htpasswd-dev-padstack` to exist and does
not modify MIAB-managed files.

Key vhost properties:

- Port 80 serves ACME challenges from MIAB's webroot and redirects everything
  else to HTTPS.
- Port 443 has server-level `auth_basic "PadStack Dev"` and proxies every path
  to LXC 100 `http://10.210.55.2:80`, including mapped WebSocket upgrade headers.
- `/_padstack-auth/` exposes only static fonts/SVG for the 401 page;
  `/401.html` is internal and returned via `error_page 401 =401 /401.html`.
- Nginx preserves the auth challenge header; do not add a second
  `WWW-Authenticate` header in the 401 location.

### Dashboard and app proxying (LXC 100)

`nginx-100.sh` deploys:

- `docs/nginx/index.html` + `assets/` → `/var/www/dev.padstack.co.uk/`
- `proxmox/nginx/nginx.conf`, `dev.padstack.co.uk`, `nginx.service`,
  `wg-quick@.service` from the Nix runtime `/opt/padstack/runtime`
- WireGuard `/etc/wireguard/wg0.conf`, preserving the private key in
  `/var/lib/padstack-proxmox/nginx-100-wg.key` and keeping the emailserver
  peer in sync.

The dashboard is a PadStack-branded responsive sidebar that lazy-loads
`/syson/`, `/pcbjam/`, and `/pi/` in same-origin iframes, supports
`#syson`/`#pcbjam`/`#pi` deep links, and preserves iframe state when switching.

## Verification

From an external machine (no Tailscale client needed):

```bash
# Unauthenticated: 401 + Basic Auth challenge
curl -sSI https://dev.padstack.co.uk/ | grep -iE '^(HTTP/|www-authenticate:)'

# HTTP redirect / ACME
curl -sSI http://dev.padstack.co.uk/ | grep -Ei '^(HTTP/|location:)'

# Certificate
echo | openssl s_client -connect dev.padstack.co.uk:443 \
  -servername dev.padstack.co.uk 2>/dev/null \
  | openssl x509 -noout -subject -issuer -ext subjectAltName -dates

# Authenticated dashboard/apps
read -rsp 'Basic Auth password: ' PW; echo
for p in / /syson/ /pcbjam/ /pi/ /pi/api/sessions /assets/padstack-favicon.svg /syson/favicon.png; do
  curl -sS -u "padstack:$PW" -o /dev/null \
    -w "%{http_code} $p\n" --max-time 20 "https://dev.padstack.co.uk$p"
done
curl -sS -u "padstack:$PW" https://dev.padstack.co.uk/ | grep '<title>PadStack Dev</title>'
curl -sS -u "padstack:$PW" https://dev.padstack.co.uk/syson/ | grep '<title>SysON</title>'
curl -sS -u "padstack:$PW" https://dev.padstack.co.uk/pcbjam/ | grep '<title>PCBJam'
curl -sS -u "padstack:$PW" https://dev.padstack.co.uk/pi/ | grep '<title>pi-web</title>'
curl -sS -u "padstack:$PW" -X POST https://dev.padstack.co.uk/syson/api/graphql \
  -H 'Content-Type: application/json' \
  --data '{"query":"{ viewer { projects { edges { node { id name } } } } }"}'
unset PW
```

Browser checks:

- HTTPS prompts for Basic Auth once with realm `PadStack Dev`.
- SysON, PCBJam, and Pi Agent load in the main window and switch via the sidebar.
- Pi can open a session, stream a response, and switch OpenCode Go models without
  WebSocket reconnection errors.
- All browser requests stay on `https://dev.padstack.co.uk/` (no requests to
  `opencode.dusky-paradise.ts.net` or Tailscale IPs).
- Narrow screens show the compact icon rail; light/dark themes match
  `padstack.co.uk`.
- Cancelling auth shows the PadStack-themed 401 page.

Container status, WireGuard, MIAB, and certbot checks:

```bash
cd /root/padstack_dev/proxmox
./all.sh status

ssh emailserver 'bash -s' <<'EOF'
nginx -t
systemctl is-active nginx mailinabox postfix dovecot nsd wg-quick@wg0 ufw certbot.timer
sha256sum /etc/nginx/conf.d/local.conf /etc/nginx/conf.d/ssl.conf
ufw status | grep 51820
for u in https://box.thebellchambers.uk/admin/ https://thebellchambers.uk/ \
         https://padstack.co.uk/ https://www.padstack.co.uk/ \
         https://differentialengineering.co.uk/; do
  curl -sk -o /dev/null -w '%{http_code} %{url_effective}\n' --max-time 10 "$u"
done
EOF
```

Expected MIAB baseline:

- `local.conf` SHA256 `2554fd3b18e48cd16488e112e0efccf5dcadad7d0d4739a35f50b9fabcb07072`
- `ssl.conf` SHA256 `90e6168feffb52137644711e047897b062d6acb46961d6670be99dc083955f7b`
- `https://box.thebellchambers.uk/admin/` → `200`
- `https://thebellchambers.uk/` → `200`
- `https://padstack.co.uk/` → `200`
- `https://www.padstack.co.uk/` → `301`
- `https://differentialengineering.co.uk/` → `403` (pre-existing baseline)

## Troubleshooting

### 401 / auth loop

- Check `/etc/nginx/.htpasswd-dev-padstack` exists, mode `640 root:www-data`,
  and contains an `apr1` hash generated by `openssl passwd -apr1`.
- Check unauthenticated response has exactly one
  `WWW-Authenticate: Basic realm="PadStack Dev"` header.
- Browsers cache Basic Auth per origin; close/reopen or clear site credentials
  after rotating the password.
- If the themed 401 page is unstyled, verify
  `/_padstack-auth/padstack-mark.svg` and fonts return `200` without auth and
  `/var/www/dev-padstack-auth/assets/` is readable by nginx.

### `/syson/`, `/pcbjam/`, or `/pi/` returns 502

```bash
cd /root/padstack_dev/proxmox
./all.sh status
./nginx-100.sh status
./syson-101.sh status
./pcbjam-102.sh status
./pi-103.sh status
```

- Check `pct exec 100 -- /opt/padstack/runtime/bin/nginx -t -c /etc/nginx/nginx.conf`.
- Check LXC 100 can reach `192.168.4.201:8080`, `192.168.4.202:3048`, and
  `192.168.4.203:8192`.
- Check app LXCs allow their port from `192.168.4.200` in ufw.
- Check `/var/log/nginx/error.log` in LXC 100.

### Pi loads but cannot start a model session

Run `./pi-103.sh set-key` and check `./pi-103.sh status`. Inspect
`ssh wyse3 'pct exec 103 -- journalctl -u pi-web -n 100 --no-pager'`. A Workspace
with an active Go subscription is required. If the UI repeatedly disconnects,
verify WebSocket upgrade headers on both nginx layers and redeploy their scripts.

### WireGuard has no handshake

```bash
ssh emailserver 'wg show; systemctl is-active wg-quick@wg0; ufw status | grep 51820'
ssh wyse1 'pct exec 100 -- bash -lc "/opt/padstack/runtime/bin/wg show; ip -4 addr show wg0; systemctl is-active wg-quick@wg0 nginx"'
```

Rerun `./nginx-100.sh setup` to resync the emailserver peer key from LXC 100.

### Certbot validation fails

Check A/AAAA DNS points to the emailserver and test an ACME challenge over IPv4
and IPv6 from the emailserver. Cloudflare proxying must be disabled for HTTP-01
or configured to pass `/.well-known/acme-challenge/` through. Check
`/var/log/letsencrypt/letsencrypt.log`.

## Rollback

- **Disable Basic Auth / app proxy only:** restore the previous vhost backup from
  `/root/zz-dev-padstack-co.uk.conf.bak.*` or replace
  `/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf` with a dashboard-only proxy to
  `http://10.210.55.2:80`, then remove `/etc/nginx/.htpasswd-dev-padstack` and
  `/var/www/dev-padstack-auth`, and run `nginx -t && systemctl reload nginx`.
- **Destroy new containers:** `cd proxmox && ./all.sh teardown --yes`. This
  destroys LXC 100, 101, 102, and 103; the stored WireGuard/API keys on
  `opencode`, Pi sessions/workspaces on `wyse3`, and old `opencode` app data
  remain untouched.
- **Restore old apps on opencode:** `systemctl enable --now syson-postgres syson
  pcbjam` and re-add the Tailscale Serve routes with
  `tailscale serve --bg --https=443 --set-path=/syson http://127.0.0.1:8080`
  and `--set-path=/pcbjam http://127.0.0.1:3048`.
- **Full public endpoint rollback (emailserver):** remove the custom vhost, delete
  `/var/www/dev-padstack-auth` and `/etc/nginx/.htpasswd-dev-padstack`, run
  `nginx -t && systemctl reload nginx`, and optionally
  `certbot delete --cert-name dev.padstack.co.uk`. MIAB managed files were never
  edited.
