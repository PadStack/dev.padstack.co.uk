# dev.padstack.co.uk over WireGuard to an nginx LXC

This documents the setup that publishes `https://dev.padstack.co.uk/` from a
Mail-in-a-Box (MIAB) host by reverse-proxying through a WireGuard tunnel to an
nginx LXC on a Proxmox host.

## Architecture

```
Internet
   |
   |  TCP 80/443 (IPv4 + IPv6)
   v
emailserver (box.thebellchambers.uk, 109.237.27.210)
   |  MIAB nginx: zz-dev-padstack-co.uk.conf
   |  TLS termination (Let's Encrypt)
   |  proxy_pass http://10.210.55.2:80
   |
   |  WireGuard wg0, UDP 51820
   |  emailserver: 10.210.55.1/30
   |  LXC:         10.210.55.2/30
   v
wyse1 Proxmox host
   |
   |  LXC 100 "nginx" (Ubuntu 24.04)
   |  nginx listening on 10.210.55.2:80
   |  /var/www/dev.padstack.co.uk/index.html
   v
Hello-world page
```

MIAB's existing nginx remains the public listener and TLS terminator. A
hostname-specific nginx vhost on the emailserver forwards only
`dev.padstack.co.uk` over the tunnel. No port forwarding, DNAT, IP forwarding,
or default-route changes are involved.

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
| LXC LAN address | `192.168.4.57/22` via DHCP (not used by the tunnel) |
| WireGuard server address | `10.210.55.1/30` |
| WireGuard LXC address | `10.210.55.2/30` |
| WireGuard port | `51820/udp` |
| Current emailserver public key | `xszUg+m3NxAw556DsgMcOMxu0zKFGDI6I3L2D8GY3Rk=` |
| Current LXC public key | `H91DLJOI2jl3N806gIanerooQ8xB6C5ZTqNJcXGH8lE=` |

Only public keys are listed here. Private keys are stored only in the
mode-`600` `/etc/wireguard/wg0.conf` files on the two hosts.

## Assumptions and requirements

- Administrative access is available as root to `emailserver` (via SSH) and to
  `wyse1` (via SSH); `pct exec`/`pct enter` is available on `wyse1`.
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

### 5. nginx hello-world page in the LXC

Inside LXC 100:

```bash
mkdir -p /var/www/dev.padstack.co.uk
cat > /var/www/dev.padstack.co.uk/index.html <<'EOF'
<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>dev.padstack.co.uk</title>
</head>
<body>
  <h1>Hello world from the nginx LXC</h1>
  <p>Served over WireGuard from LXC 100 on wyse1.</p>
</body>
</html>
EOF
chmod 755 /var/www/dev.padstack.co.uk
chmod 644 /var/www/dev.padstack.co.uk/index.html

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

The directory mode must be `755` (not `700`), otherwise nginx workers return
`403 Forbidden`.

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
curl -sS -H 'Host: dev.padstack.co.uk' http://10.210.55.2/ | grep 'Hello world'
```

Verify from the emailserver through the tunnel:

```bash
curl -sS -H 'Host: dev.padstack.co.uk' http://10.210.55.2/ | grep 'Hello world'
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

### 7. MIAB nginx reverse-proxy vhost

Create `/etc/nginx/conf.d/zz-dev-padstack-co.uk.conf` on the emailserver:

```bash
cat > /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf <<'EOF'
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
- No changes to MIAB's mail, DNS, or existing web vhosts are required.

Validate before reloading; never reload if `nginx -t` fails:

```bash
nginx -t && systemctl reload nginx
```

If a certificate or file is missing, `nginx -t` will fail and the running
nginx keeps serving the previous configuration. Fix the error before reloading.

### 8. Verification

From an external machine:

```bash
curl -sSI http://dev.padstack.co.uk/ | sed -n '1,8p'
curl -sS https://dev.padstack.co.uk/ | grep 'Hello world'
echo | openssl s_client -connect dev.padstack.co.uk:443 \
  -servername dev.padstack.co.uk 2>/dev/null \
  | openssl x509 -noout -subject -issuer -ext subjectAltName -dates
```

Expected:

- HTTP returns `301` with `Location: https://dev.padstack.co.uk/`.
- HTTPS returns `200` and the hello-world text.
- Certificate is issued by Let's Encrypt for `dev.padstack.co.uk`.
- If IPv6 is configured on the client, test it too from the emailserver:

```bash
ssh emailserver
curl -4 -sS -o /dev/null -w 'IPv4 %{http_code}\n' https://dev.padstack.co.uk/
curl -6 -sS -o /dev/null -w 'IPv6 %{http_code}\n' https://dev.padstack.co.uk/
```

Verify the tunnel and LXC:

```bash
ssh emailserver 'wg show; curl -sS -H "Host: dev.padstack.co.uk" http://10.210.55.2/ | grep "Hello world"'
ssh wyse1 'pct exec 100 -- bash -c "systemctl is-active wg-quick@wg0 nginx; wg show"'
```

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

Then apply the change through MIAB's normal web update/reload path. This was
not used in the current deployment because `dev.padstack.co.uk` is not a MIAB
mail/web domain.

## Troubleshooting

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

On the emailserver:

```bash
rm -f /etc/nginx/conf.d/zz-dev-padstack-co.uk.conf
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
