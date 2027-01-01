# PadStack per-user/per-project Pi worker broker

Undeployed source lives here; `proxmox/pi-103.sh setup` installs, enables, and
restarts these brokers in LXC 103. The existing legacy single-user `pi-web`
service on port 8192 remains for reference only and is not public-routed.

The trusted control plane at `192.168.4.204` calls a Python standard-library
broker at `192.168.4.203:8193`. Each active user gets at most one selected
project allocation, a persistent Linux account/home, and a pi-web worker on a
port from `8200` through `8204`. Five workers can run simultaneously. Switching
a user's project retains that user's port/home and restarts only that worker.

## Isolation and persistent state

For canonical user UUID `U` and project UUID `P`, the broker creates:

- A deterministic locked system account `piw_<26 lowercase base32 chars>`
  encoding the full UUID (`/usr/sbin/nologin`). Distinct UIDs prevent same-UID
  process/signal/env access between users.
- Persistent home `/var/lib/pi-workers/U`, mode `0700`, on `wyse3` host path
  `/var/lib/padstack/pi-103-workers` mounted into LXC 103 at `/var/lib/pi-workers`.
- Root-only instance environment `/var/lib/pi-workers/.units/<account>.env`
  containing project UUID, user UUID, port, and a random per-user access token.
- Persistent token map `/var/lib/pi-workers/api-tokens.json`.
- Persistent port/native state `/var/lib/pi-workers/broker-state.json`.
- Unit `padstack-pi-worker@<account>.service`.

On recreation the broker re-creates missing accounts and repairs ownership of
the private home tree recursively without following symlinks (unmapped host
UIDs are skipped). It also configures `.pi/agent/settings.json` and
`models.json` once, pointing OpenCode Go at the loopback credential broker
(`http://127.0.0.1:8194/inference/go/openai/v1`). Existing managed
`models.json` files that still contain the old broken loopback base URL are
atomically migrated without changing custom keys; custom, invalid, symlink, or
non-regular configuration files are never rewritten.

The worker launcher is `/opt/padstack/pi-worker/start-worker.sh`; secrets are
exported from the root-only systemd environment file inside the launcher, never
passed as bwrap command-line arguments. The mount shape is:

```text
--unshare-all --share-net --die-with-parent
--ro-bind / /
--tmpfs /var/lib/padstack/projects
--bind /var/lib/padstack/projects/P /workspace
--tmpfs /var/lib/pi-workers
--bind /var/lib/pi-workers/U /home/pi
--tmpfs /tmp
--proc /proc
--dev /dev
--chdir /workspace
--setenv HOME /home/pi
```

`/workspace` and `/home/pi` existing mountpoints are created by `pi-103.sh`.
Bubblewrap is part of the locked Nix Pi runtime at
`/opt/padstack/pi-runtime/bin/bwrap` (flake.nix includes `bubblewrap`).
`PI_WEB_PI_COMMAND` uses the locked Pi binary, and pi-web runs as the unique
worker account. Workers can write only the selected project and own home;
system/config paths and sibling projects/homes are not visible.

The broker waits for token-authenticated pi-web HTTP readiness after start or
switch before returning success, eliminating transient 502 responses. DELETE
stops only that worker and preserves its account/home/token for future use.

## Prerequisites and install

Within LXC 103: Python 3, systemd/useradd, the locked Pi runtime (including
bwrap and Node), locked pi-web build, existing `/workspace`, `/home/pi`, the
persistent worker mount at `/var/lib/pi-workers`, and canonical SMB project
tree at `/var/lib/padstack/projects`. `pi-103.sh` creates/checks all of these.

Manual source install (the lifecycle script normally does this):

```bash
cd /root/padstack-pi/worker   # copied from proxmox/pi/worker
./install.sh                  # writes /opt/padstack/pi-worker and units only
```

Then create `/opt/padstack/pi-worker/broker.env` mode 0600 containing
`PADSTACK_AGENT_TOKEN` (same value as control `AGENT_TOKEN` in
`/var/lib/padstack-proxmox/control-104.secrets`), and:

```bash
systemctl enable --now padstack-pi-worker-broker.service
systemctl restart opencode-broker.service  # from ../api-broker
```

The broker strips its bearer secret from child environments. Control is the
only network client allowed to ports 8193 and 8200–8204 via UFW; public users
reach these only through authenticated control proxy. `pi-103.sh` also installs
redirect UFW rules for legacy 8192 from LXC 100.

## API

All `/v1/workspaces/...` endpoints require exactly one header:

```text
Authorization: Bearer PADSTACK_AGENT_TOKEN
```

`GET /health` is unauthenticated liveness/capacity JSON.

| Method and path | Body | Behavior |
| --- | --- | --- |
| `GET /health` | None | Status, allocated worker count, capacity. |
| `PUT /v1/workspaces/{userUUID}` | `{"project_id":"projectUUID"}` | Validate project, create/reuse account/home/token, allocate port, restart this worker, wait for HTTP readiness, return allocation with `access_token`. |
| `GET /v1/workspaces/{userUUID}` | None | Return allocation + current systemd status. Control uses it to detect an inactive worker after reboot/recreate and PUT to recover. |
| `DELETE /v1/workspaces/{userUUID}` | None | Stop worker, free port allocation; home/token preserved. |

UUIDs must be canonical hyphenated; uppercase is normalized. Non-UUID paths,
encoded traversal, symlink projects, unknown JSON fields, bad content types,
and oversized bodies are rejected. No shell=True or shell concatenation.
`409 capacity_exhausted` when all five ports are allocated.

Control passes the per-user `access_token` to pi-web as
`X-PadStack-Worker-Token` on HTTP and WebSocket upgrade requests after
verifying membership/selection. Clients never supply this header. The same
random token is given to the sandbox as `OPENCODE_API_KEY`; pi-web/worker
config uses it for the loopback OpenCode broker described in `../api-broker`.
The real OpenCode key never enters the worker environment.

## Tests

```bash
cd /root/padstack_dev/proxmox/pi/worker
python3 -m unittest discover -s tests -v
bash -n install.sh start-worker.sh
```

Tests use temp project/home trees and fake subprocess/account/systemd layers;
they never run real useradd/systemctl/installer. Coverage includes auth,
input/UUID/path/symlink rejection, distinct accounts, ports/state persistence,
switching/restart, teardown/home retention, rollback, no-shell calls, and the
launcher isolation flags.

Live integration is performed through control with a registered account and
project, plus `./pi-103.sh recreate --yes` followed by worker recovery checks.
