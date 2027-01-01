# AGENTS.md — PadStack Dev

## Read first

- `proxmox/README.md` (containers, storage, runtime services, secrets)
- `docs/nginx/README.md` (public TLS/auth flow, workspaces, verification)
- `control/README.md` and `proxmox/pi/worker/README.md` (API/runtime internals)
- Repo is `/root/padstack_dev`. External source is `/root/PCBJam` (read `CLAUDE.md`) and `/root/SysON` (read `README.md`; selfhost wrapper whose `syson/` submodule tracks `PadStack/syson`). Changes there are not tracked here.

## Architecture and invariants

- Public flow: browser → `emailserver` MIAB nginx (TLS/ACME, **no Basic Auth**) → WireGuard `10.210.55.1`↔`.2` → LXC 100 nginx (`wyse1`, `192.168.4.200`) → control LXC 104 (`wyse4`, `.204:8081`). Control checks sessions/membership and routes to PCBJam 102 (`wyse1`, `.202:3048`), isolated SysON runtimes 101 (`wyse2`, `.201:8100-8104`), and isolated Pi workers 103 (`wyse3`, `.203:8200-8204`).
- LXC 100 forwards `/api/`, `/syson/`, `/pcbjam/`, `/pi/` unchanged to control and clears client-supplied trusted headers; control strips app prefixes when proxying upstream. Keep `absolute_redirect off`; map WebSocket headers at both nginx layers.
- Control enforces private project membership; admins do **not** bypass project ACLs. PCBJam gets a signed `X-PadStack-Identity`; Pi gets only the selected worker token. Never let client-supplied trusted headers reach upstreams.
- Canonical projects live only on encrypted SMB3 `PROXMOX:/MediaPool/padstack-dev` (100 GiB quota), host-mounted at `/var/lib/padstack/smb/projects` on wyse1–4 and bind-mounted into containers. No independently writable local copies or fallback writes during SMB outages.
- `samba-padstack.sh` is additive only (new dataset/share/bind mount); never edit personal Samba shares/files on LXC 109. Tailscale Serve `/syson` and `/pcbjam` on `opencode` are retired (404 intentional); do not reintroduce Tailscale for dev apps.
- Nix owns runtime dependencies in LXCs 100–103; LXC 104 runs a static Go control binary plus stdlib Python SysML sync, while SysON/Pi brokers are stdlib Python in 101/103. Pi uses locked Nix Pi 1.12.0/pi-web 0.15.9 plus the checked-in patch; never restore upstream `npx ...@latest`. The real OpenCode key must stay out of worker sandboxes; loopback broker 8194 injects it per-user.
- SysON has one PostgreSQL database/role and on-demand runtime per project. Control's app proxy revives stopped persisted runtimes after reboot/recreate. Persisted broker state/envs are under `/var/lib/syson`; do not move them back to container-only paths.
- Pi persists worker homes/tokens/state on `wyse3:/var/lib/padstack/pi-103-workers`; treat permissions/ownership and symlink safety carefully there. Five Pi workers are supported; five warm SysON JVMs have not been memory-tested in the 4 GiB SysON LXC.
- Retained legacy services: SysON on `8080` and Pi on `8192` (Pi cannot see the project tree) are installed but not public-routed. Do not point public routes back at them.
- No backup jobs/offsite copy exist. Archive records 7-day purge retention but no automatic deletion runs. Model sync covers textual `Model/*.sysml`; SysON diagrams live only in its PostgreSQL database.

## Operations (run from `opencode` as root)

```bash
cd /root/padstack_dev/proxmox
./all.sh status
./all.sh setup                 # idempotent; Samba → control 104 → SysON 101 → PCBJam 102 → Pi 103 → nginx 100 → emailserver
./samba-padstack.sh setup|status
./control-104.sh|syson-101.sh|pcbjam-102.sh|pi-103.sh|nginx-100.sh {setup|status|teardown|recreate} [--yes]
./emailserver-vhost.sh deploy|status
./pi-103.sh set-key            # interactive OpenCode Go key update; never commit it
```

- Do **not** run `teardown`/`recreate --yes` without explicit user approval. They destroy container root disks but preserve SMB projects and host persistent dirs; do not delete those host dirs without approval.
- Persistent data: `wyse2:/var/lib/padstack/syson-101` → `/var/lib/syson`; `wyse4:/var/lib/padstack/control-104` → `/var/lib/padstack/state`; `wyse3:/var/lib/padstack/pi-103` → `/var/lib/pi`; `wyse3:/var/lib/padstack/pi-103-workers` → `/var/lib/pi-workers`.
- Secrets are root-only under `/var/lib/padstack-proxmox/`: `control-104.secrets` (initial admin password, OTP/identity/agent secrets), `miab-admin-padstack.credentials`, `pi-103-opencode-api-key`, `nginx-100-wg.key`, `samba-padstack-dev.credentials`. Never commit or print them.
- Fixed/reserved IPs are `.200`–`.204`; defaults live in `proxmox/config.env`. Setup aborts if a configured IP responds.
- Scripts SSH to `wyse1`–`wyse4`, `proxmox`, `emailserver`, copying `/root/.ssh/id_ed25519` (then `/etc/ssh/wyse-keys/id_ed25519`; override `SSH_KEY_SOURCE`) to a temporary mode-600 file.
- Edit source in `proxmox/nginx/`; deploy dashboard changes with `./nginx-100.sh setup` and public vhost changes with `./emailserver-vhost.sh deploy`.

## MIAB constraints

- Never edit MIAB-managed `/etc/nginx/conf.d/local.conf` or `ssl.conf`. Expected SHA256: `local.conf` `2554fd3b18e48cd16488e112e0efccf5dcadad7d0d4739a35f50b9fabcb07072`; `ssl.conf` `90e6168feffb52137644711e047897b062d6acb46961d6670be99dc083955f7b`.
- Keep ACME HTTP-01 on port 80 unauthenticated; verify with `certbot renew --dry-run --no-random-sleep-on-renew`.
- OTP mail authenticates via MIAB mailbox `padstack-dev@padstack.co.uk` on `box.thebellchambers.uk:587` STARTTLS. `admin@padstack.co.uk` is an existing-admin-forwarded alias with permitted sender `padstack-dev@padstack.co.uk`; MIAB rejects `admin@` as a direct mailbox. Do not disturb existing mailboxes/aliases.
- After email changes verify `nginx -t`, MIAB services/sites/mail listeners, both managed hashes, and certbot dry-run.

## Verification

GitHub Actions (`.github/workflows/ci.yml`) runs fast checks on PRs, pushes to `main`, and manual dispatch; it requires no Nix, SSH, or live hosts. CI uses `actions/checkout@v7` (required for this SHA-256 repo) and `setup-go@v6` with `control/go.mod`, then runs `gofmt -l`, `go test ./...`, `go vet ./...`, `bash -n` on all `proxmox/**/*.sh`, `py_compile` on the four broker/sync modules, Pi worker tests, and OpenCode broker tests under `sudo` (the broker requires its token file root-owned, mode 600). Focused local commands:

```bash
# Control (Go); single test: go test -run '^TestName$' ./...
cd /root/padstack_dev/control
nix shell nixpkgs#go -c bash -lc 'gofmt -w . && go test ./... && go vet ./...'

# Pi worker broker; single: cd tests && python3 -m unittest -v test_broker.ManagerTestCase.test_name
cd /root/padstack_dev/proxmox/pi/worker
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover -s tests -v

# Loopback OpenCode broker (run as root; CI uses sudo)
cd /root/padstack_dev/proxmox/pi/api-broker
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest -v test_opencode_broker.py

# PCBJam backend; focused file: append test/padstack.test.ts to vitest run
cd /root/PCBJam
nix develop -c bash -lc 'pnpm --dir web/backend test && pnpm --dir web/backend typecheck'
nix develop -c bash -lc 'pnpm --dir web/backend exec vitest run test/padstack.test.ts'

# Full upstream pi-web suite (on opencode; Wyse-native oxlint/oxfmt SIGILL)
/root/padstack_dev/proxmox/pi/check-pi-web.sh
```

- Validate scripts with `bash -n`; validate Python broker/sync files with `python3 -m py_compile`.
- Live checks: `./all.sh status`; unauthenticated `/api/workspace`, `/syson/`, `/pcbjam/`, `/pi/` must return `401` while `/login.html` is `200`. Browser regression must cover login/project selection/admin, OTP registration, private-project denial, PCBJam save/conflict, SysON sync/conflict, Pi sandbox/no external requests, and membership revocation.
- A first-ever isolated SysON project database can take ~90s to initialize; legacy SysON startup is ~30s. First PCBJam build mirrors ~792 MB CDN assets; LXC 102 disk is 24 GiB.

## Git/Nix quirks

- Repo uses Git SHA-256 object format; do not reinitialize as SHA-1. Nix flake commands against this git repo can fail with hash-length confusion; use `path:/root/padstack_dev#...` or a non-git copy.
- `proxmox/flake.lock` pins LXC 100 runtime; `proxmox/pi/flake.lock` pins Pi runtime (including bubblewrap). SysON/PCBJam use their own flakes and local histories.

## Delegation policy

You are an orchestrator. Your job is to plan, delegate, verify, and report — not to do the work yourself.

- Before any task: list the work and pick the owning subagent. Launch it; do not start reading or editing files yourself.
- `explore`: any question needing more than one or two file reads, a grep/glob sweep, or a web lookup.
- `general`: multi-step implementation, refactors, test fixes, anything probably >1 tool call.
- Launch independent subagents in parallel in one message when the tasks don't depend on each other.
- Work inline only for a single trivial edit whose target you already have in context.
- When a subagent reports back, verify its file:line claims; send follow-up work back to a subagent rather than taking over.
- Never paste large file contents or long command output into your own context; ask the subagent for a summary.

## Issue-driven development

- `PadStack/dev.padstack.co.uk` is the central issue tracker and PR review repo. All open issues are eligible; triage for acceptance criteria, comment questions, and mark `needs-info`/`blocked` instead of guessing. Unless the user names an issue, pick the oldest or highest priority.
- Pull issues with:

  ```bash
  gh issue list --repo PadStack/dev.padstack.co.uk --state open --limit 50 --json number,title,labels,assignees,createdAt,updatedAt
  gh issue view <n> --repo PadStack/dev.padstack.co.uk --comments
  ```

- One issue → branch/worktree → PR. Branch `issue/<n>-<slug>`; assign yourself and use `in-progress`/`review`/`needs-info`/`blocked` and priority labels. PR review gate: no merge or deploy without explicit user approval; destructive recreate/teardown needs separate explicit approval.
- Orchestrator delegates to `explore`/`general` per Delegation policy, verifies diff and tests, and uses the focused Verification commands.
- External repos: PCBJam local/fork mapping is `origin` = `PadStack/pcbjam`, `upstream` = `PCBJam/pcbjam`. SysON upstream source fork is `PadStack/syson`; the self-host wrapper is the dedicated private repo `PadStack/syson-selfhost`. Changes to the SysON fork/submodule must update the self-host pin separately. Public forks have issues disabled; never leak private issue details into public PRs or commits.
- Cross-repo refs: dev PR uses `Closes #N`; external PR uses `Refs PadStack/dev.padstack.co.uk#N` plus a standalone public description. The central issue closes once all linked PRs merge and verification/deploy are complete.
- Labels: defaults `bug`/`enhancement`/`documentation` plus workflow labels `needs-info`, `blocked`, `in-progress`, `review`, `infrastructure`, and `priority:high`/`priority:normal`/`priority:low`. Templates: `.github/ISSUE_TEMPLATE/issue.yml`, `.github/PULL_REQUEST_TEMPLATE.md`; CI: `.github/workflows/ci.yml`.

## Output style
- Answer first. No preamble, no restating the question, no "I'll now…" narration.
- Default ≤ 10 lines of prose. Detail only if asked.
- Never summarize work already visible in tool output — cite `path:line`.
- Don't narrate tool calls. One status line only if work spans turns.
- If blocked, ask one question; otherwise pick and state the choice in one line.
- Reference code by path; don't paste it unless asked.
- End when done: no recap, no "let me know if…", no offers.
