# PadStack Dev workspace: dev.padstack.co.uk over WireGuard and Tailscale

This documents the setup that publishes `https://dev.padstack.co.uk/`, a
PadStack-branded workspace with a sidebar and two webapps (SysON and PCBJam) in
the main window. The dashboard is served from an nginx LXC on a Proxmox host
over a WireGuard tunnel; the emailserver reverse-proxies the two apps over its
existing Tailscale connection. HTTPS is protected by HTTP Basic Auth with a
themed PadStack error page.

## Architecture

```
Internet browser (no Tailscale client required)
   |
   |  HTTPS 443 (IPv4 + IPv6), Basic Auth
   v
emailserver (box.thebellchambers.uk, 109.237.27.210)
   |  MIAB nginx: zz-dev-padstack-co.uk.conf
   |  TLS termination (Let's Encrypt) + auth_basic
   |
   |-- /, /assets/* ------------------> WireGuard wg0 (UDP 51820)
   |                                     emailserver 10.210.55.1/30
   |                                     LXC         10.210.55.2/30
   |                                     v
   |                                   wyse1 Proxmox host -> LXC 100 "nginx"
   |                                     nginx on 10.210.55.2:80
   |                                     PadStack Dev dashboard + assets
   |                                     iframes /syson/ and /pcbjam/
   |
   |-- /syson/, /pcbjam/ -------------> HTTPS 100.116.138.114
                                         SNI/Host opencode.dusky-paradise.ts.net
                                         over emailserver's Tailscale connection
                                         v
                                       opencode.dusky-paradise.ts.net
                                         /syson (SysON) and /pcbjam (PCBJam)
```

MIAB's existing nginx remains the public listener and TLS terminator. A
hostname-specific nginx vhost on the emailserver forwards the dashboard to LXC
100 over WireGuard and proxies `/syson/` and `/pcbjam/` to the Tailscale
upstream, keeping all browser requests same-origin on `dev.padstack.co.uk`. No
port forwarding, DNAT, IP forwarding, default-route changes, or extra Tailscale
clients are involved.

## Current deployment reference

| Item | Value |
| --- | --- |
| Public domain | `dev.padstack.co.uk` |
| Public IPv4 | `109.237.27.210` |
| Public IPv6 | `2a01:7e00::f03c:95ff:fe9d:4dc6` |
| MIAB primary hostname | `box.thebellchambers.uk` |
| MIAB storage root | `/home/user-data` |
| MIAB managed nginx files | `/etc/nginx/conf.d/local.conf`, `/etc/nginx/conf.d/ssl.conf` |
| MIAB ACME webroot | `/home/user-data/ssl/lets_encrypt/webroot` |
| Proxmox host | `wyse1` (`192.168.4.11/22`) |
| LXC | VMID `100`, name `nginx`, Ubuntu 24.04.5 LTS |
| LXC LAN address | DHCP-assigned (not used by the tunnel) |
| WireGuard server address | `10.210.55.1/30` |
| WireGuard LXC address | `10.210.55.2/30` |
| WireGuard port | `51820/udp` |
| Current emailserver public key | `xszUg+m3NxAw556DsgMcOMxu0zKFGDI6I3L2D8GY3Rk=` |
| Current LXC public key | `H91DLJOI2jl3N806gIanerooQ8xB6C5ZTqNJcXGH8lE=` |
| Emailserver Tailscale address | `100.68.78.55` (`emailserver.dusky-paradise.ts.net`) |
| Tailscale upstream | `opencode.dusky-paradise.ts.net` (`100.116.138.114`) |
| Proxied app paths | `/syson/`, `/pcbjam/` |
| Basic Auth username | `padstack` (password generated at setup; not stored in repo) |
| Basic Auth credentials file | `/etc/nginx/.htpasswd-dev-padstack` (mode `640`, `root:www-data`) |
| Themed 401 page | `/var/www/dev-padstack-auth/401.html`; assets at `/_padstack-auth/` |
| Dashboard source in repo | `docs/nginx/index.html`, `docs/nginx/401.html`, `docs/nginx/assets/` |

Only public keys are listed here. Private keys are stored only in the
mode-`600` `/etc/wireguard/wg0.conf` files on the two hosts.

## Assumptions and requirements

- Administrative access is available as root to `emailserver` (via SSH) and to
  `wyse1` (via SSH); `pct exec`/`pct enter` is available on `wyse1`.
- The emailserver is already enrolled in Tailscale and can reach
  `opencode.dusky-paradise.ts.net` over the tailnet. The reverse proxy uses the
  stable Tailscale IP `100.116.138.114` with upstream SNI/Host
  `opencode.dusky-paradise.ts.net` and verifies its Let's Encrypt certificate
  against the system CA bundle. Using the IP literal means nginx does not
  resolve MagicDNS at startup, so a tailscaled/MagicDNS issue at boot cannot
  prevent MIAB nginx from starting.
- The browser only talks to `https://dev.padstack.co.uk/`; it does not need to
  be on the tailnet. Because the emailserver proxies the tailnet apps publicly,
  the vhost is protected by HTTP Basic Auth. SysON and PCBJam are therefore
  reachable from the internet by anyone with the credentials.
- The browser controls the native Basic Auth prompt, so its appearance cannot
  be customised beyond the realm name `PadStack Dev`. The custom PadStack-themed
  `401` HTML page is shown when authentication is cancelled or fails; it
  returns HTTP `401` with the `WWW-Authenticate` challenge preserved.
- Basic Auth credentials are generated at deployment time, stored only in
  `/etc/nginx/.htpasswd-dev-padstack`, and never committed to Git or placed in
  the webroot.
- The dashboard loads local copies of Roboto Flex/Roboto Mono and the PadStack
  mark/favicon from `docs/nginx/assets/`; it does not hotlink assets from
  `padstack.co.uk`.
- If the `opencode` Tailscale address or certificate changes, update the
  `proxy_pass` IP or `proxy_ssl_name` in the emailserver vhost.
- MIAB already owns TCP 80/443 on the emailserver's shared public IPv4 and
  IPv6 addresses and is managed by MIAB. Do not replace MIAB's nginx config or
  try DNAT for only one hostname: all MIAB domains share the same listener.
- MIAB uses `ufw` and currently has incoming denied except MIAB ports, with
  routing/forwarding disabled. That is compatible with this reverse-proxy
  setup; only `51820/udp` needs to be opened.
- The emailserver kernel has WireGuard support (`wireguard` module present;
  observed kernel `5.15.0-208-generic`).
- The Proxmox host kernel and LXC support WireGuard (`wireguard-tools` inside
  an unprivileged LXC works; observed Proxmox kernel `7.0.14-36-pve`).
- The LXC has outbound network access, systemd, and NAT via the LAN router.
  The LXC initiates the WireGuard connection, so no inbound port forward is
  needed on `wyse1` or the LAN router.
- `wyse1` has Proxmox firewall disabled. If enabled later, allow outbound UDP
  51820 from the LXC and do not block the established return traffic.
- `dev.padstack.co.uk` DNS is at Cloudflare in the current setup and has both
  an `A` record pointing to `109.237.27.210` and an `AAAA` record pointing to
  `2a01:7e00::f03c:95ff:fe9d:4dc6`. If only IPv4 is desired, omit the `AAAA`
  record and the IPv6 nginx listeners.
- If MIAB hosts the parent domain's DNS, create the record in the MIAB admin
  panel's Custom DNS section instead of editing zone files directly. Do not add
  `dev.padstack.co.uk` as a new MIAB mail domain just to publish a web page:
  that would create mail/DNS configuration that is not needed.
- The LXC's LAN IP is DHCP-assigned and may change. The tunnel uses its fixed
  WireGuard address, so the LAN IP does not need to be static.
- The custom nginx file on the emailserver is named with a `zz-` prefix so it
  sorts after MIAB's `local.conf`. This keeps MIAB's primary hostname as
  nginx's default server. It is not a MIAB-managed file.
- Certbot on the emailserver uses its default `/etc/letsencrypt` state, which
  is separate from MIAB's certbot state under
  `/home/user-data/ssl/lets_encrypt`. MIAB's certbot-managed certificates are
  not touched.
- The current setup uses Let's Encrypt HTTP-01 validation over both IPv4 and
  IPv6. Ports 80 and 443 are already allowed through MIAB's ufw rules.
- The emailserver is running Ubuntu 22.04-era nginx `1.18.0`; the vhost uses
  `listen 443 ssl http2;`, matching MIAB's existing syntax. On newer nginx
  where that is deprecated it still works, but can be changed to
  `listen 443 ssl; http2 on;` if desired.
- The LAN nginx has no firewall enabled in the current setup and listens only
  on `10.210.55.2:80`. If a firewall is enabled there, allow TCP 80 from
  `10.210.55.1` only.

## Replication

Run commands on the indicated host. Replace the example keys generated below;
do not reuse the current deployment's private keys.

Set these variables in your notes/shell for reference:

```bash
DOMAIN=dev.padstack.co.uk
EMAILSERVER_IP=109.237.27.210
EMAILSERVER_IPV6=2a01:7e00::f03c:95ff:fe9d:4dc6
WG_SERVER_IP=10.210.55.1
WG_LXC_IP=10.210.55.2
WG_PORT=51820
LXC_HOST=wyse1
LXC_ID=100
```

### 1. Preflight checks on the emailserver

```bash
ssh emailserver
grep -R "dev.padstack.co.uk" /etc/nginx/conf.d/ /home/user-data/www/ 2>/dev/null \
  || echo "no existing vhost"

openssl x509 -in /home/user-data/ssl/ssl_certificate.pem -noout -ext subjectAltName

ip -4 route
ufw status verbose
sha256sum /etc/nginx/conf.d/local.conf /etc/nginx/conf.d/ssl.conf \
  > /tmp/miab-nginx.sha256
```

Record the baseline HTTP status codes for existing sites if desired:

```bash
for u in https://box.thebellchambers.uk/ https://thebellchambers.uk/ \
         https://padstack.co.uk/ https://www.padstack.co.uk/ \
         https://differentialengineering.co.uk/; do
  code=$(curl -sk -o /dev/null -w '%{http_code}' --max-time 10 "$u" || true)
  echo "$code $u"
done
```

Check the Proxmox host and LXC from the admin workstation:

```bash
ssh wyse1 'hostname; pveversion; pct list; ip -4 route'
ssh wyse1 'pct exec 100 -- hostname; pct exec 100 -- ip -4 addr show; pct exec 100 -- ip -4 route'
```

### 2. DNS

`dev.padstack.co.uk` must resolve to the emailserver before certificate issuance.

At the DNS provider (Cloudflare in the current setup), create:

- `A dev` -> `109.237.27.210`
- `AAAA dev` -> `2a01:7e00::f03c:95ff:fe9d:4dc6` (only if using IPv6)

If MIAB is authoritative for `padstack.co.uk`, add the equivalent custom A/AAAA
record(s) in the MIAB admin panel under Custom DNS for `padstack.co.uk`.

Verify from the emailserver:

```bash
dig +short A dev.padstack.co.uk
dig +short AAAA dev.padstack.co.uk
```

### 3. WireGuard on the LXC

From an admin shell on the workstation (for example, after exiting the
emailserver SSH session):

```bash
ssh wyse1
pct enter 100
```

Inside LXC 100:

```bash
apt-get update
DEBIAN_FRONTEND=noninteractive apt-get install -y nginx wireguard-tools

umask 077
mkdir -p /etc/wireguard
wg genkey > /etc/wireguard/wg0.key
wg pubkey < /etc/wireguard/wg0.key > /etc/wireguard/wg0.pub
cat /etc/wireguard/wg0.pub
```

Copy the printed LXC public key into the emailserver config below.

Create `/etc/wireguard/wg0.conf` on the LXC. Replace
`<EMAILSERVER_PUBLIC_KEY>` with the emailserver public key from the next step.

```bash
cat > /etc/wireguard/wg0.conf <<EOF
[Interface]
Address = 10.210.55.2/30
PrivateKey = $(cat /etc/wireguard/wg0.key)

[Peer]
PublicKey = <EMAILSERVER_PUBLIC_KEY>
Endpoint = 109.237.27.210:51820
AllowedIPs = 10.210.55.1/32
PersistentKeepalive = 25
EOF
chmod 600 /etc/wireguard/wg0.conf
rm -f /etc/wireguard/wg0.key /etc/wireguard/wg0.pub
```

Key points:

- `AllowedIPs` is only `10.210.55.1/32`; no default route or LAN route is
  redirected into the tunnel.
- `PersistentKeepalive = 25` keeps the LXC's NAT mapping open.
- The LXC initiates the connection to the emailserver's public
  `109.237.27.210:51820`; no inbound forward is needed on the Proxmox host.

Do not start `wg-quick@wg0` until the emailserver peer is configured, or expect
the handshake to remain absent until then. It can be started after the next
section.

### 4. WireGuard on the emailserver

On `emailserver`:

```bash
ssh emailserver
apt-get update
DEBIAN_FRONTEND=noninteractive apt-get install -y wireguard-tools
modprobe wireguard

umask 077
mkdir -p /etc/wireguard
wg genkey > /etc/wireguard/wg0.key
wg pubkey < /etc/wireguard/wg0.key > /etc/wireguard/wg0.pub
cat /etc/wireguard/wg0.pub
```

Copy the printed emailserver public key into the LXC config, and copy the LXC
public key into the emailserver config below.

Create `/etc/wireguard/wg0.conf` on the emailserver:

```bash
cat > /etc/wireguard/wg0.conf <<EOF
[Interface]
Address = 10.210.55.1/30
ListenPort = 51820
PrivateKey = $(cat /etc/wireguard/wg0.key)

[Peer]
PublicKey = <LXC_PUBLIC_KEY>
AllowedIPs = 10.210.55.2/32
EOF
chmod 600 /etc/wireguard/wg0.conf
rm -f /etc/wireguard/wg0.key /etc/wireguard/wg0.pub
```

Open only the WireGuard UDP port in MIAB's ufw firewall, then enable/start the
tunnel:

```bash
ufw allow 51820/udp comment 'WireGuard dev.padstack.co.uk'
systemctl enable wg-quick@wg0
systemctl start wg-quick@wg0
```

Start the LXC side (from `wyse1`/LXC 100):

```bash
systemctl enable wg-quick@wg0
systemctl start wg-quick@wg0
```

Verify the tunnel from the emailserver:

```bash
wg show
ping -c2 10.210.55.2
```

A `latest handshake` should appear on both sides after traffic or the
keepalive fires.

### 5. PadStack Dev workspace in the LXC

The dashboard source is kept in the repo under `docs/nginx/`:

- `index.html` — responsive PadStack-themed sidebar shell. It lazy-loads
  `/syson/` and `/pcbjam/` in same-origin iframes, switches via `#syson` /
  `#pcbjam`, and preserves iframe state when switching back.
- `assets/` — local Roboto Flex/Roboto Mono fonts, PadStack mark, and favicon
  copied from `padstack.co.uk` so the page does not hotlink external assets.

From an admin workstation with a checkout of this repo:

```bash
REPO_DIR=/root/padstack_dev
ssh wyse1 'pct exec 100 -- mkdir -p /var/www/dev.padstack.co.uk'
tar -C "$REPO_DIR/docs/nginx" -cf - index.html assets \
  | ssh wyse1 'pct exec 100 -- tar -xf - -C /var/www/dev.padstack.co.uk'
ssh wyse1 'pct exec 100 -- bash -lc "
  chmod 755 /var/www/dev.padstack.co.uk /var/www/dev.padstack.co.uk/assets /var/www/dev.padstack.co.uk/assets/fonts
  find /var/www/dev.padstack.co.uk -type f -exec chmod 644 {} +
"'
```

Inside LXC 100, create the nginx site (skip this part if it already exists):

```bash
cat > /etc/nginx/sites-available/dev.padstack.co.uk <<'EOF'
server {
    listen 10.210.55.2:80;
    server_name dev.padstack.co.uk;

    root /var/www/dev.padstack.co.uk;
    index index.html;

    location / {
        try_files $uri $uri/ =404;
    }
}
EOF
chmod 644 /etc/nginx/sites-available/dev.padstack.co.uk

rm -f /etc/nginx/sites-enabled/default
ln -sfn /etc/nginx/sites-available/dev.padstack.co.uk \
  /etc/nginx/sites-enabled/dev.padstack.co.uk
```

The webroot and asset directories must be mode `755` (not `700`), otherwise
nginx workers return `403 Forbidden`. The LXC nginx only listens on
`10.210.55.2:80`, so it is reachable only from the emailserver over WireGuard;
public access and Basic Auth are enforced by the emailserver vhost.

Make nginx wait for the WireGuard interface at boot, because it binds to
`10.210.55.2`:

```bash
mkdir -p /etc/systemd/system/nginx.service.d
cat > /etc/systemd/system/nginx.service.d/wireguard.conf <<'EOF'
[Unit]
After=wg-quick@wg0.service
Wants=wg-quick@wg0.service
EOF
chmod 644 /etc/systemd/system/nginx.service.d/wireguard.conf

systemctl daemon-reload
systemctl enable wg-quick@wg0
systemctl enable nginx
systemctl restart wg-quick@wg0
systemctl restart nginx
```

Verify from inside the LXC:

```bash
nginx -t
systemctl is-active wg-quick@wg0 nginx
curl -sS -H 'Host: dev.padstack.co.uk' http://10.210.55.2/ \
  | grep '<title>PadStack Dev</title>'
curl -sSI -H 'Host: dev.padstack.co.uk' http://10.210.55.2/assets/padstack-favicon.svg
```

Verify from the emailserver through the tunnel:

```bash
curl -sS -H 'Host: dev.padstack.co.uk' http://10.210.55.2/ \
  | grep '<title>PadStack Dev</title>'
curl -sSI -H 'Host: dev.padstack.co.uk' http://10.210.55.2/assets/padstack-favicon.svg
```

### 6. Let's Encrypt certificate on the emailserver

Issue a dedicated certificate using MIAB's ACME webroot. Certbot's default
`/etc/letsencrypt` state is separate from MIAB's certbot state, so this does
not alter MIAB-managed certificates.

MIAB installs `certbot` on the emailserver; if it is missing, install it with
`apt-get update && apt-get install -y certbot`.

On `emailserver`:

```bash
mkdir -p /home/user-data/ssl/lets_encrypt/webroot

certbot certonly --webroot \
  -w /home/user-data/ssl/lets_encrypt/webroot \
  -d dev.padstack.co.uk \
  --non-interactive --agree-tos --register-unsafely-without-email \
  --deploy-hook "systemctl reload nginx"
```

If you prefer an expiry notice email, replace
`--register-unsafely-without-email` with `--email you@example.com` when
registering a new account.

Before adding the custom vhost, MIAB's default port-80 vhost already serves
`/.well-known/acme-challenge/` from that webroot, so the initial HTTP-01
validation succeeds. The new vhost below repeats the ACME location so renewals
continue to work.

Check the certificate and timer:

```bash
certbot certificates
systemctl is-active certbot.timer
certbot renew --dry-run --no-random-sleep-on-renew
```

Without `--no-random-sleep-on-renew`, certbot 1.21 may sleep several minutes
before a non-interactive renewal/dry run; the installed systemd timer handles
that delay normally.

### 7. Themed 401 page, Basic Auth, and nginx vhost on the emailserver

#### 7a. Deploy the themed 401 page and its public static assets

The custom `401` page reuses the dashboard's PadStack mark and fonts. It is
served from `/var/www/dev-padstack-auth`; only its static assets under
`/_padstack-auth/` are publicly reachable, while the HTML itself is internal
and used via `error_page 401`.

From the admin workstation:

```bash
REPO_DIR=/root/padstack_dev
ssh emailserver 'rm -rf /var/www/dev-padstack-auth && mkdir -p /var/www/dev-padstack-auth'
tar -C "$REPO_DIR/docs/nginx" -cf - 401.html assets \
  | ssh emailserver 'tar -xf - -C /var/www/dev-padstack-auth'
ssh emailserver 'chmod 755 /var/www/dev-padstack-auth /var/www/dev-padstack-auth/assets /var/www/dev-padstack-auth/assets/fonts
  find /var/www/dev-padstack-auth -type f -exec chmod 644 {} +'
```

#### 7b. Create the Basic Auth credentials

On the emailserver, generate a strong random password for user `padstack`. The
plaintext is printed once for saving in a password manager; only an `apr1`
hash is stored:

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

To rotate the password later, rerun those generation/write/`chown`/`chmod`
steps and then `nginx -t && systemctl reload nginx`. To change the username,
replace `padstack` in the `printf` line.

#### 7c. Create `/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf`

On the emailserver:

```bash
cp -a /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf \
  /root/zz-dev-padstack-co.uk.conf.pre-poc 2>/dev/null || true

cat > /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf <<'EOF'
# PadStack Dev — dashboard from LXC 100 plus SysON and PCBJam reverse-proxied
# over the emailserver's existing Tailscale connection. Basic Auth protects
# all HTTPS content; ACME HTTP-01 stays public on port 80.

map $http_upgrade $dev_padstack_connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    listen 80;
    listen [::]:80;
    server_name dev.padstack.co.uk;
    server_tokens off;

    location /.well-known/acme-challenge/ {
        root /home/user-data/ssl/lets_encrypt/webroot;
    }

    location / {
        return 301 https://dev.padstack.co.uk$request_uri;
    }
}

server {
    listen 443 ssl http2;
    listen [::]:443 ssl http2;
    server_name dev.padstack.co.uk;
    server_tokens off;

    ssl_certificate     /etc/letsencrypt/live/dev.padstack.co.uk/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/dev.padstack.co.uk/privkey.pem;

    client_max_body_size 64m;

    auth_basic "PadStack Dev";
    auth_basic_user_file /etc/nginx/.htpasswd-dev-padstack;

    error_page 401 =401 /401.html;

    location = /401.html {
        auth_basic off;
        internal;
        root /var/www/dev-padstack-auth;
        add_header Cache-Control "no-store" always;
    }

    location ^~ /_padstack-auth/ {
        auth_basic off;
        alias /var/www/dev-padstack-auth/assets/;
        types {
            font/woff2 woff2;
            image/svg+xml svg;
        }
        access_log off;
        expires 1h;
    }

    location = /syson {
        return 301 /syson/;
    }

    location = /pcbjam {
        return 301 /pcbjam/;
    }

    location /syson/ {
        proxy_pass https://100.116.138.114;
        proxy_ssl_server_name on;
        proxy_ssl_name opencode.dusky-paradise.ts.net;
        proxy_ssl_verify on;
        proxy_ssl_trusted_certificate /etc/ssl/certs/ca-certificates.crt;
        proxy_ssl_verify_depth 3;

        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Host $host;
        proxy_set_header X-Forwarded-Prefix /syson;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $dev_padstack_connection_upgrade;

        proxy_buffering off;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;

        proxy_redirect https://opencode.dusky-paradise.ts.net/ /;
        proxy_redirect http://opencode.dusky-paradise.ts.net/ /;
    }

    location /pcbjam/ {
        proxy_pass https://100.116.138.114;
        proxy_ssl_server_name on;
        proxy_ssl_name opencode.dusky-paradise.ts.net;
        proxy_ssl_verify on;
        proxy_ssl_trusted_certificate /etc/ssl/certs/ca-certificates.crt;
        proxy_ssl_verify_depth 3;

        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Host $host;
        proxy_set_header X-Forwarded-Prefix /pcbjam;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $dev_padstack_connection_upgrade;

        proxy_buffering off;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;

        proxy_redirect https://opencode.dusky-paradise.ts.net/ /;
        proxy_redirect http://opencode.dusky-paradise.ts.net/ /;
    }

    location / {
        proxy_pass http://10.210.55.2:80;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Host $host;
        proxy_redirect off;
    }
}
EOF
chmod 644 /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf
```

Why this is safe for MIAB:

- Only `dev.padstack.co.uk` matches these server blocks; other hostnames still
  match MIAB's generated vhosts in `local.conf`.
- The `zz-` filename sorts after `local.conf` in
  `/etc/nginx/conf.d/*.conf`, so MIAB's primary hostname remains nginx's
  default server for unmatched names.
- MIAB only rewrites `local.conf` and `ssl.conf`; this separate file is not
  managed by MIAB.
- `proxy_pass` uses the literal Tailscale IP `100.116.138.114`; nginx never
  needs MagicDNS to start. Upstream TLS verification uses
  `proxy_ssl_name opencode.dusky-paradise.ts.net` with the system CA bundle.
- `auth_basic` is server-level on 443, so the dashboard, its assets, and both
  proxied app paths all require credentials. ACME HTTP-01 on port 80 remains
  unauthenticated for renewals.
- `/_padstack-auth/` serves only the static fonts/SVG needed by the styled
  `401` page; `/401.html` itself is internal. Nginx's auth challenge header is
  preserved on the custom 401 response (do not re-add a second
  `WWW-Authenticate` header, or the browser receives duplicates).
- No changes to MIAB's mail, DNS, or existing web vhosts are required.

Validate before reloading; never reload if `nginx -t` fails:

```bash
nginx -t && systemctl reload nginx
```

If a certificate or file is missing, `nginx -t` will fail and the running
nginx keeps serving the previous configuration. Fix the error before reloading.

### 8. Verification

From an external machine (a Tailscale client is not required):

```bash
# Unauthenticated: 401 + one Basic Auth challenge + themed page body
curl -sSI https://dev.padstack.co.uk/ | sed -n '1,12p'
curl -sS https://dev.padstack.co.uk/ | grep '<title>Authentication required — PadStack</title>'

# Public 401-page assets; internal /401.html should be 404
curl -sSI https://dev.padstack.co.uk/_padstack-auth/padstack-mark.svg | head -n 1
curl -sSI https://dev.padstack.co.uk/_padstack-auth/fonts/roboto-flex-latin.woff2 | head -n 1
curl -sSI https://dev.padstack.co.uk/401.html | head -n 1

# HTTP redirect and certificate
curl -sSI http://dev.padstack.co.uk/ | grep -Ei '^(HTTP/|location:)'
echo | openssl s_client -connect dev.padstack.co.uk:443 \
  -servername dev.padstack.co.uk 2>/dev/null \
  | openssl x509 -noout -subject -issuer -ext subjectAltName -dates

# Authenticated dashboard, assets, and proxied apps
read -rsp 'Basic Auth password for padstack: ' PW; echo
for p in / /syson/ /pcbjam/ /assets/padstack-favicon.svg /assets/fonts/roboto-flex-latin.woff2; do
  curl -sS -u "padstack:$PW" -o /dev/null \
    -w "%{http_code} $p\n" --max-time 20 "https://dev.padstack.co.uk$p"
done
curl -sS -u "padstack:$PW" https://dev.padstack.co.uk/ | grep '<title>PadStack Dev</title>'
curl -sS -u "padstack:$PW" https://dev.padstack.co.uk/syson/ | grep '<title>SysON</title>'
curl -sS -u "padstack:$PW" https://dev.padstack.co.uk/pcbjam/ | grep '<title>PCBJam'
curl -sSI -u "padstack:$PW" https://dev.padstack.co.uk/syson | grep -Ei '^(HTTP/|location:)'
curl -sSI -u "padstack:$PW" https://dev.padstack.co.uk/pcbjam | grep -Ei '^(HTTP/|location:)'
unset PW
```

Expected:

- HTTP returns `301` with `Location: https://dev.padstack.co.uk/`.
- Unauthenticated HTTPS returns `401` with exactly one
  `WWW-Authenticate: Basic realm="PadStack Dev"` header and the PadStack-themed
  auth page body.
- `/_padstack-auth/` assets return `200` without auth (woff2 served as
  `font/woff2`, SVG as `image/svg+xml`); `/401.html` returns `404` externally.
- Authenticated `/` returns `200` with the PadStack Dev dashboard; `/syson/`
  and `/pcbjam/` return `200` with their app HTML; app assets and API calls
  under `/syson/` and `/pcbjam/` return `200`.
- `/syson` and `/pcbjam` return `301` to the trailing-slash URLs.
- Certificate is issued by Let's Encrypt for `dev.padstack.co.uk`.
- If IPv6 is configured on the client, test it too from the emailserver:

```bash
ssh emailserver
curl -4 -sS -u 'padstack:REPLACE_PASSWORD' -o /dev/null -w 'IPv4 %{http_code}\n' https://dev.padstack.co.uk/
curl -6 -sS -u 'padstack:REPLACE_PASSWORD' -o /dev/null -w 'IPv6 %{http_code}\n' https://dev.padstack.co.uk/
```

Verify ACME renewal remains unauthenticated:

```bash
ssh emailserver
d=/home/user-data/ssl/lets_encrypt/webroot/.well-known/acme-challenge
f="authcheck-$$"
echo "acme-ok" > "$d/$f"
curl -4 -sS "http://dev.padstack.co.uk/.well-known/acme-challenge/$f"
curl -6 -sS "http://dev.padstack.co.uk/.well-known/acme-challenge/$f"
rm -f "$d/$f"
certbot renew --dry-run --no-random-sleep-on-renew
```

Verify the tunnel and LXC:

```bash
ssh emailserver 'wg show; curl -sS -H "Host: dev.padstack.co.uk" http://10.210.55.2/ | grep "<title>PadStack Dev</title>"'
ssh wyse1 'pct exec 100 -- bash -c "systemctl is-active wg-quick@wg0 nginx; wg show"'
```

Verify the Tailscale upstream and proxied app behavior:

```bash
ssh emailserver 'tailscale status | grep -w opencode; curl -sSI https://opencode.dusky-paradise.ts.net/syson/ | head -n 1'
```

Browser verification (normal browser, no Tailscale client needed):

- Loading `https://dev.padstack.co.uk/` prompts for Basic Auth once.
- SysON loads in the main window at `/syson/`; clicking PCBJam switches to
  `/pcbjam/` and back without reloading the previously loaded app.
- `#syson` / `#pcbjam` deep links select the right app.
- All network requests stay on `https://dev.padstack.co.uk/` (no browser
  requests to `opencode.dusky-paradise.ts.net`).
- Light/dark colour schemes match `padstack.co.uk`; narrow screens show the
  compact icon rail.
- The custom 401 page appears if the login prompt is cancelled/fails.

Verify MIAB was not disturbed:

```bash
ssh emailserver
nginx -t
sha256sum -c /tmp/miab-nginx.sha256
systemctl is-active nginx mailinabox postfix dovecot nsd ufw wg-quick@wg0
ufw status | grep 51820

for u in https://box.thebellchambers.uk/admin/ \
         https://thebellchambers.uk/ https://padstack.co.uk/ \
         https://www.padstack.co.uk/ \
         https://differentialengineering.co.uk/; do
  curl -sk -o /dev/null -w '%{http_code} %{url_effective}\n' --max-time 10 "$u"
done
```

Observed healthy statuses in the current deployment:

- Unauthenticated `https://dev.padstack.co.uk/` -> `401`
- Authenticated `https://dev.padstack.co.uk/` -> `200`
- Authenticated `/syson/` and `/pcbjam/` -> `200`
- `https://box.thebellchambers.uk/admin/` -> `200`
- `https://thebellchambers.uk/` -> `200`
- `https://padstack.co.uk/` -> `200`
- `https://www.padstack.co.uk/` -> `301`
- `https://differentialengineering.co.uk/` -> `403` (pre-existing baseline)
- Mail listeners on 25, 465, 587, 993, 995, 4190 remain present on IPv4 and
  IPv6.

## Alternative if `dev.padstack.co.uk` is already a MIAB web domain

If the subdomain is already a mail/web domain managed by MIAB, MIAB can
generate the proxy vhost and certificate itself. In that case do not add the
custom `zz-` nginx file; add this to
`/home/user-data/www/custom.yaml` instead:

```yaml
dev.padstack.co.uk:
  proxies:
    /: http://10.210.55.2:80#pass-http-host
```

Add `#web-sockets` if needed:

```yaml
    /: http://10.210.55.2:80#pass-http-host,web-sockets
```

Then apply the change through MIAB's normal web update/reload path. That
alternative only covers proxying the dashboard to the LXC; it does not provide
the custom Basic Auth/401 page or the `/syson/` and `/pcbjam/` Tailscale
reverse-proxy locations documented above. It was not used in the current
deployment because `dev.padstack.co.uk` is not a MIAB mail/web domain.

## Troubleshooting

### Basic Auth returns 401 or the login keeps reappearing

Check the credentials file permissions and hash from the emailserver:

```bash
ls -l /etc/nginx/.htpasswd-dev-padstack
curl -sSI -u 'padstack:REPLACE_PASSWORD' https://dev.padstack.co.uk/ | head -n 5
curl -sSI https://dev.padstack.co.uk/ | grep -i '^www-authenticate:'
```

- The file must be readable by nginx workers (`640`, `root:www-data`) and use
  an `apr1` hash generated by `openssl passwd -apr1`.
- Unauthenticated responses must contain exactly one
  `WWW-Authenticate: Basic realm="PadStack Dev"` header. Duplicate headers
  happen if a second `add_header WWW-Authenticate` is added to the 401
  location; nginx already preserves the auth challenge header.
- Authenticate over HTTPS only. The HTTP server redirects to HTTPS except for
  `/.well-known/acme-challenge/`.
- Browsers cache Basic Auth credentials per origin; close/reopen the browser or
  clear site credentials after rotating the password.
- If the themed 401 page is unstyled, check
  `/_padstack-auth/padstack-mark.svg` and the woff2 files return `200` without
  auth, and that `/var/www/dev-padstack-auth/assets/` is readable by nginx.

### SysON or PCBJam returns 502 or an app loads blank

The emailserver proxies these paths over its Tailscale connection to
`100.116.138.114`. Check from the emailserver:

```bash
tailscale status | grep -w opencode
curl -sSI --max-time 10 https://opencode.dusky-paradise.ts.net/syson/ | head -n 5
curl -sSI --max-time 10 https://opencode.dusky-paradise.ts.net/pcbjam/ | head -n 5
test -r /etc/ssl/certs/ca-certificates.crt && echo CA-file-present
```

Check the nginx error log for TLS verification or upstream errors:

```bash
tail -n 50 /var/log/nginx/error.log
nginx -t
```

- If the `opencode` node's Tailscale IP changes, update `proxy_pass` in both
  app locations.
- If its certificate/SNI name changes, update `proxy_ssl_name`.
- Confirm browser requests stay on `https://dev.padstack.co.uk/`; if an app
  emits an absolute redirect to `opencode.dusky-paradise.ts.net`, extend
  `proxy_redirect` or fix the upstream base URL.
- SysON's API calls should hit `/syson/api/...` and PCBJam assets should hit
  `/pcbjam/...` on the same origin. Use browser DevTools to confirm no
  cross-origin/tailnet requests are attempted.

### WireGuard has no handshake

On both hosts:

```bash
wg show
```

On the emailserver:

```bash
ufw status | grep 51820
ip -4 route | grep 10.210.55
ip -6 route | grep 10.210.55 || true
```

On the LXC:

```bash
ip -4 addr show wg0
ip -4 route
```

Check that:

- Public keys match across the two peer blocks.
- The LXC endpoint is `109.237.27.210:51820`.
- `51820/udp` is open in ufw and any cloud/provider firewall in front of the
  emailserver.
- Proxmox firewall on `wyse1` is disabled or permits outbound UDP 51820.
- The LXC has outbound internet access.

### LXC nginx returns 403 locally

The web root directory is not traversable by the nginx worker user:

```bash
chmod 755 /var/www/dev.padstack.co.uk
chmod 644 /var/www/dev.padstack.co.uk/index.html
```

### nginx on the LXC fails to start

If `listen 10.210.55.2:80;` is configured but the interface is down, starting
nginx fails to bind. Check:

```bash
systemctl status wg-quick@wg0 nginx
ip -4 addr show wg0
systemctl show nginx -p After -p Wants | tr ' ' '\n' | grep wg-quick
```

Ensure the systemd drop-in exists and `wg-quick@wg0` is enabled and running.

### Certbot validation fails

Check DNS and both address families from the emailserver:

```bash
dig +short A dev.padstack.co.uk
dig +short AAAA dev.padstack.co.uk
curl -4 -sSI http://dev.padstack.co.uk/.well-known/acme-challenge/test 2>&1 | head
curl -6 -sSI http://dev.padstack.co.uk/.well-known/acme-challenge/test 2>&1 | head
```

If an `AAAA` record is present but the emailserver has broken IPv6, remove the
`AAAA` record or fix IPv6 reachability. If Cloudflare proxying is enabled,
disable the proxy for the record (or ensure HTTP-01 can pass through) during
certificate issuance. Check `/var/log/letsencrypt/letsencrypt.log` for details.

### `nginx -t` fails after adding the vhost

The most likely causes are a missing certificate file or a syntax typo. Do not
reload nginx until `nginx -t` succeeds; the running nginx configuration remains
unchanged while the test fails. Check:

```bash
ls -l /etc/letsencrypt/live/dev.padstack.co.uk/
nginx -t
```

## Rollback

### Disable the POC apps and Basic Auth only

If the pre-POC dashboard-only vhost backup exists on the emailserver:

```bash
cp -a /root/zz-dev-padstack-co.uk.conf.pre-poc /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf
rm -f /etc/nginx/.htpasswd-dev-padstack
rm -rf /var/www/dev-padstack-auth
nginx -t && systemctl reload nginx
```

Otherwise remove the `/syson/`, `/pcbjam/`, `auth_basic`, `error_page`,
`/401.html`, and `/_padstack-auth/` blocks from
`/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf` manually, then delete
`/etc/nginx/.htpasswd-dev-padstack` and `/var/www/dev-padstack-auth` and run
`nginx -t && systemctl reload nginx`. The existing Tailscale setup on the
emailserver is not modified by this POC.

### Full rollback

On the emailserver:

```bash
rm -f /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf
rm -f /etc/nginx/.htpasswd-dev-padstack
rm -rf /var/www/dev-padstack-auth
nginx -t && systemctl reload nginx
certbot delete --cert-name dev.padstack.co.uk
ufw delete allow 51820/udp
systemctl disable --now wg-quick@wg0
rm -f /etc/wireguard/wg0.conf
```

On LXC 100:

```bash
systemctl disable --now nginx wg-quick@wg0
rm -f /etc/nginx/sites-enabled/dev.padstack.co.uk \
      /etc/nginx/sites-available/dev.padstack.co.uk
rm -rf /var/www/dev.padstack.co.uk
rm -f /etc/systemd/system/nginx.service.d/wireguard.conf
rmdir /etc/systemd/system/nginx.service.d 2>/dev/null || true
rm -f /etc/wireguard/wg0.conf
systemctl daemon-reload
```

Optionally remove the `dev` DNS `A`/`AAAA` records at Cloudflare (or wherever
the zone is hosted). MIAB-managed nginx files were never edited, so there is
nothing to restore for MIAB web serving; verify with `sha256sum -c
/tmp/miab-nginx.sha256` if the baseline file is still present.
