# PadStack Dev

PadStack Dev is a self-hosted, auth-protected multi-user engineering workspace at
[dev.padstack.co.uk](https://dev.padstack.co.uk). Users register with an approved
email, verify via one-time code, and work in private projects they own or join.
Each selected project brings together three tools:

- **PCBJam** — browser-based KiCad project editing backed by a writable,
  revision-checked backend.
- **SysON** — SysML modelling in an isolated per-project SysON runtime, with
  two-way sync for textual `Model/*.sysml` files.
- **Pi** — a per-user coding assistant sandbox that sees only the selected
  project, with the upstream model key kept outside the sandbox.

Project membership is enforced by the control plane; administrators do **not**
bypass private-project access controls.

## Architecture at a glance

```text
browser ──HTTPS──▶ emailserver nginx (TLS/ACME, no Basic Auth)
                       │ WireGuard
                       ▼
                 LXC 100 nginx (dashboard/static UI, /api/, /syson/, /pcbjam/, /pi/)
                       ▼
                 LXC 104 control (sessions, membership, app proxying)
                       ├──▶ LXC 102 PCBJam  (signed project identity)
                       ├──▶ LXC 101 SysON   (isolated runtime per project)
                       └──▶ LXC 103 Pi      (isolated worker per user)
```

- nginx clears client-supplied trusted headers; control checks sessions and
  project membership before proxying, strips app prefixes, and keeps the
  original origin for WebSockets.
- PCBJam receives a short-lived signed identity; Pi receives only the selected
  worker's token; SysON runtimes each have their own PostgreSQL database/role.
- Canonical projects live only on the encrypted SMB3 share on `PROXMOX`, mounted
  into the containers. There are no independently writable local copies.
- There are currently no backup jobs or offsite copies. Archive records a
  seven-day purge-retention date, but no automatic deletion runs. SysON diagrams
  live only in SysON's PostgreSQL database.

## Repository layout

- [`docs/nginx/`](docs/nginx/README.md) — public TLS/auth entrypoint,
  dashboard/login/admin static UI, and deployment/verification docs.
- [`control/`](control/README.md) — Go control-plane API: registration, OTP,
  sessions, admin, projects/memberships, workspace proxy, and sync endpoints.
- [`proxmox/`](proxmox/README.md) — container lifecycle/provisioning scripts,
  nginx/WireGuard/Samba setup, SysON/Pi brokers and sync service, and scripts
  for LXCs 100–104.
- [`proxmox/pi/worker/`](proxmox/pi/worker/README.md) — isolated per-user Pi
  worker broker and runtime details.
- [`.github/`](.github/workflows/ci.yml) — CI workflow and issue/PR templates.
- [`AGENTS.md`](AGENTS.md) and [`opencode.json`](opencode.json) — operational
  invariants, verification commands, issue workflow, and agent model config.

PCBJam and SysON source live in their own repositories outside this repo.

## Quickstart and lifecycle

Run deployment commands from `opencode` as root:

```bash
cd /root/padstack_dev/proxmox
./all.sh status
./all.sh setup                 # idempotent full deployment
./samba-padstack.sh setup|status
./control-104.sh|syson-101.sh|pcbjam-102.sh|pi-103.sh|nginx-100.sh {setup|status|teardown|recreate} [--yes]
./emailserver-vhost.sh deploy|status
./pi-103.sh set-key            # interactive OpenCode Go key update
```

`all.sh setup` runs in order: Samba storage → control 104 → SysON 101 → PCBJam
102 → Pi 103 → nginx 100 → emailserver vhost.

Safety notes: do **not** run `teardown` or `recreate --yes` without explicit
approval — they destroy container root disks, though SMB projects and host
persistent directories are preserved. Do not delete persistent host directories
without explicit approval. Secrets and credentials are root-only files outside
Git; never commit or print them. Edit nginx source under `proxmox/nginx/` and
deploy with `./nginx-100.sh setup` / `./emailserver-vhost.sh deploy`.

## Testing and CI

[GitHub Actions CI](.github/workflows/ci.yml) runs on pull requests, pushes to
`main`, and manual dispatch; it needs no Nix, SSH, or live hosts. It checks:

- Control plane: `gofmt`, `go test ./...`, `go vet ./...`.
- Shell scripts: `bash -n` for every `proxmox/**/*.sh`.
- Python: `py_compile` for broker/sync modules, Pi worker tests, and OpenCode
  broker tests (run under `sudo` because the token file must be root-owned).
- Live/public verification (unauthenticated `/api/workspace`, `/syson/`,
  `/pcbjam/`, `/pi/` return `401`; `/login.html` returns `200`; `./all.sh status`,
  certbot dry-run) is documented in [`docs/nginx/README.md`](docs/nginx/README.md).
  Focused local test commands and browser regression expectations are in
  [`AGENTS.md`](AGENTS.md).

## Documentation and contributing

- [Proxmox containers, storage, services, and secrets](proxmox/README.md)
- [Public entrypoint, workspaces, and verification](docs/nginx/README.md)
- [Control plane API and security behaviour](control/README.md)
- [Pi worker broker](proxmox/pi/worker/README.md)

Work is tracked in `PadStack/dev.padstack.co.uk` using an issue-driven flow: one
issue → branch `issue/<n>-<slug>` → PR using the template with `Closes #N`.
Assign yourself, use workflow labels (`in-progress`, `review`, `needs-info`,
`blocked`), and do not merge or deploy without explicit user approval.
Destructive recreate/teardown requires separate explicit approval. Full details
and conventions are in [`AGENTS.md`](AGENTS.md).

## License

This project is licensed under the [MIT License](LICENSE).
