# PadStack control plane

A pure-Go control plane for PadStack Dev. It provides account registration and verification, cookie sessions, administration, private project ownership/membership, filesystem provisioning, `/api/workspace`, authenticated application proxying, signed PCBJam identities, Pi/SysON runtime allocation, and SysML sync status/conflict APIs. It owns the public application routing beneath LXC 100; nginx Basic Auth is retired.

## Build and run

Go 1.24 or newer is required. `modernc.org/sqlite` is pure Go, so CGO is not needed:

```sh
go test ./...
CGO_ENABLED=0 go build -trimpath -o padstack-control ./cmd/padstack-control
./padstack-control
```

`go.mod` and `go.sum` pin the dependency graph. The binary needs write access to the SQLite file (including its WAL sidecars), project root, and—only in development file-mail mode—the mail directory. The parent directory of `PADSTACK_DB` must already exist.

### Environment

| Variable | Default | Meaning |
| --- | --- | --- |
| `PADSTACK_DB` | **required** | SQLite database path. |
| `PADSTACK_PROJECT_ROOT` | **required** | Absolute project-storage path. It must be a real directory, not a symlink. New directories are mode `0700`. |
| `PADSTACK_LISTEN_ADDR` | `127.0.0.1:8080` | `net/http` listen address. Keep it behind the staging reverse proxy. |
| `PADSTACK_ADMIN_EMAIL` | `admin@padstack.co.uk` | Bootstrap administrator email, used only on first database initialization. |
| `PADSTACK_ADMIN_PASSWORD` | **required on first initialization** | Bootstrap administrator password. There is no hard-coded password. It is ignored on an initialized database. |
| `PADSTACK_SEED_DOMAINS` | `padstack.co.uk,thebellchambers.co.uk` | Comma-separated initial exact domain allowlist. No wildcard or subdomain matching is performed. |
| `PADSTACK_SEED_EMAILS` | empty | Comma-separated initial individual allowed email addresses. |
| `PADSTACK_SESSION_TTL` | `24h` | Absolute session lifetime, as a Go duration. |
| `PADSTACK_OTP_TTL` | `10m` | Verification/reset OTP lifetime. |
| `PADSTACK_OTP_SECRET` | generated on first initialization | Optional external HMAC secret, at least 32 bytes. Without it, a random 32-byte secret is generated and persisted in the database. Changing an external secret invalidates outstanding OTPs. |
| `PADSTACK_COOKIE_SECURE` | `true` | Sets the cookie `Secure` attribute. Keep enabled in production. Development may explicitly set `false` for plain HTTP. |
| `PADSTACK_ORIGINS` | empty | Comma-separated allowed web origins, for example `https://dev.padstack.co.uk`. Entries contain only scheme and host, with no path. Strongly recommended when the public origin is fixed. |
| `PADSTACK_TRUST_PROXY` | `false` | If true, same-origin checks honor `X-Forwarded-Proto` and `X-Forwarded-Host`. Enable only when a trusted proxy overwrites those headers. |

Seed settings are deliberately applied **once**. Restarting with different seed values does not create another administrator or replace administrator-managed allowlists. Use the admin APIs after initialization.

Runtime proxy/secret variables used by the deployed service:

| Variable | Meaning |
| --- | --- |
| `PADSTACK_IDENTITY_SECRET` | HS256 secret used to mint 2-minute PCBJam project identity tokens. |
| `PADSTACK_AGENT_TOKEN` | Bearer token shared with SysON/Pi runtime brokers. |
| `PADSTACK_PCBJAM_UPSTREAM` | PCBJam Caddy origin, default `http://192.168.4.202:3048`. |
| `PADSTACK_PI_BROKER_URL` | Pi worker broker origin, default `http://192.168.4.203:8193`. |
| `PADSTACK_SYSON_BROKER_URL` | SysON project broker origin, default `http://192.168.4.201:8195`. |

The `/api/workspace` endpoint returns the selected project and app URLs.
`/pcbjam/`, `/syson/`, `/pi/` are authenticated reverse proxies. PCBJam requests
receive a signed `X-PadStack-Identity`; Pi requests receive only the selected
worker's token. Client-supplied header values are stripped. SysON proxy calls
re-allocate through the broker on demand, recovering stopped persisted runtimes.

### Mail

`PADSTACK_MAIL_MODE` is `smtp` (the default) or `file`.

SMTP settings:

| Variable | Meaning |
| --- | --- |
| `PADSTACK_SMTP_ADDR` | Required `host:port` submission address. |
| `PADSTACK_SMTP_HOST` | Optional TLS server name/authentication host; defaults to the host in `SMTP_ADDR`. |
| `PADSTACK_SMTP_USERNAME` | Optional SMTP PLAIN authentication username. |
| `PADSTACK_SMTP_PASSWORD` | Optional SMTP PLAIN authentication password. |
| `PADSTACK_MAIL_FROM` | Required plain sender address, without a display name. |

SMTP uses `net/smtp`, requires the server to advertise STARTTLS, and negotiates TLS 1.2 or newer before authentication or message data. There is no plaintext fallback and no implicit-TLS/port-465 mode. Delivery is synchronous; failures are logged without message contents or codes and do not change generic auth responses.

For local development and integration tests:

```sh
export PADSTACK_MAIL_MODE=file
export PADSTACK_MAIL_DIR=/var/tmp/padstack-development-mail
```

File mode writes randomly named mode-`0600` `.eml` files. **The files contain live OTPs and recipient addresses.** Use a directory outside the source tree, protect it, and do not use file mode in production. Tests use their own temporary directories outside the source tree.

## Security and data behavior

- Passwords use Argon2id with per-password 16-byte random salts, 32-byte keys, 64 MiB memory, three iterations, and parallelism two. Encoded hashes include their parameters for future migration.
- Verification and password-reset codes are random six-digit values. Only HMAC-SHA-256 hashes are stored. Codes expire, are single-use, allow five failed comparisons, replace earlier active codes for the same purpose, and are send-limited to one per minute and five per hour per user/purpose. Send rate limits retain the generic `202` response without sending mail.
- Session cookies contain a random 256-bit opaque value; only SHA-256 token hashes are stored. Cookies are `HttpOnly`, `SameSite=Lax`, `Path=/`, have an absolute expiry, and are `Secure` by default. Secure cookies use the `__Host-padstack_session` name. Login creates a new session; logout, suspension, and password reset revoke applicable sessions.
- Every mutating endpoint requires `Content-Type: application/json` and the non-simple header `X-PadStack-JSON: 1`. If `Origin` is supplied it must exactly match `PADSTACK_ORIGINS`, or the request's same origin when no allowlist is configured. Cross-origin, `null`, malformed, and path-bearing origins are rejected. Non-browser clients may omit `Origin`, but never the custom header. No CORS opt-in headers are emitted.
- Public endpoints are limited to health and the specified register/verify/resend/login/logout/forgot/reset flows. All other endpoints require an active session. Administrator and project role checks are applied on every protected request. Suspended users cannot authenticate even with an existing cookie.
- Registration, resend, forgot-password, login, verification, and reset responses avoid account-existence details. Administrator activation can explicitly activate a pending user without OTP.
- Domain matching is exact and case-insensitive after normalization: `user@sub.padstack.co.uk` and `user@evilpadstack.co.uk` do not match `padstack.co.uk`. Allowlist changes affect future registrations, not existing users.
- At least one active administrator must remain. Only active users can be administrators. Only existing active users can be added as project editors.
- Administrators do **not** receive implicit access to private projects. A nonmember receives `404`; a known editor attempting an owner-only action receives `403`.
- Users may belong to multiple projects, but `user_selections.user_id` is a primary key: selecting a project atomically replaces the user's previous selection. Archived projects cannot be selected. Archive, member removal, and suspension clear applicable selections.
- Project UUIDs are generated server-side. Client-supplied IDs are rejected as unknown JSON fields, and directory names are never derived from names or emails.

### Project filesystem

Creation produces:

```text
<PADSTACK_PROJECT_ROOT>/<server-generated-uuid>/
├── README.md
├── KiCad/
│   └── <uuid>.kicad_pro
├── Model/
└── Assets/
```

The `.kicad_pro` file is a minimal JSON skeleton. Project rename/patch operations never rename the immutable UUID directory.

On ordinary creation errors, the database transaction rolls back and only the directory newly created by that operation is removed. UUID collisions are skipped without opening, altering, or deleting the pre-existing path. New files use exclusive creation to avoid following a pre-existing link.

Archive is soft and immediate file deletion never occurs. It stores `archived_at` and `purge_after = archived_at + 7 days`. Restore clears that metadata. Purge requires the owner, archived state, and the current time at or after `purge_after`; there is no automatic purge job. Purge validates the UUID/root containment and uses `Lstat`/unlink semantics. A project-root symlink is removed as a link, nested symlinks are not traversed, and external targets are left untouched.

No backup jobs are started by this service.

## HTTP API

All request and response bodies are JSON unless noted. Mutations need the headers described above. Examples use `BODY` to mean a JSON object and return the common error shape `{"error":"..."}`.

### Health and auth

| Method and path | Access | Body / behavior |
| --- | --- | --- |
| `GET /healthz` | Public | Checks SQLite and returns `{"status":"ok"}`; `503` if unavailable. |
| `POST /api/auth/register` | Public | `{email,password}`. Password is 12+ characters and at most 128 bytes. Always `202` for valid requests, whether allowed, denied, or duplicate. New allowed pending users receive an OTP. |
| `POST /api/auth/verify` | Public | `{email,otp}`. Activates a pending user, consumes the OTP, creates a session cookie, and returns `200`. |
| `POST /api/auth/resend` | Public | `{email}`. Generic `202`; sends only for a pending account within send limits. |
| `POST /api/auth/login` | Public | `{email,password}`. Active users only. Returns the safe user object and a new session cookie; invalid/pending/suspended credentials receive the same `401`. |
| `POST /api/auth/logout` | Public/idempotent | Empty JSON object. Revokes the presented session if any, clears the cookie, returns `204`. CSRF headers are still required. |
| `POST /api/auth/forgot` | Public | `{email}`. Generic `202`; active accounts receive a reset OTP within send limits. |
| `POST /api/auth/reset` | Public | `{email,otp,new_password}`. Consumes active reset codes, updates the password, revokes all user sessions, and clears the current cookie. |
| `GET /api/auth/me` | Active user | Returns the user plus `selected_project_id` (or `null`). |

Verification does not use a bearer token in the URL, and raw OTPs/session tokens are never returned in JSON.

### Administration

All paths below require an active administrator.

| Method and path | Body / behavior |
| --- | --- |
| `GET /api/admin/allow/domains` | Returns `{"domains":[...]}`. |
| `POST /api/admin/allow/domains` | `{domain}`; normalized add, idempotent. |
| `DELETE /api/admin/allow/domains/{domain}` | Idempotent removal; `204`. |
| `GET /api/admin/allow/emails` | Returns `{"emails":[...]}`. |
| `POST /api/admin/allow/emails` | `{email}`; normalized individual allow, idempotent. |
| `DELETE /api/admin/allow/emails/{email}` | Idempotent removal; `204`. |
| `GET /api/admin/users` | Returns `{"users":[...]}` without password hashes. |
| `PATCH /api/admin/users/{uuid}` | `{status:"active"|"suspended"}` and/or `{admin:boolean}`. Activation verifies pending users if needed. Suspension revokes sessions and selection but preserves project memberships. Last-active-admin and active-admin invariants return `409`. |

### Projects and members

All paths require an active authenticated user and the stated membership role. List/get operations include archived projects visible through membership. Other write operations require active project state unless noted.

| Method and path | Role | Body / behavior |
| --- | --- | --- |
| `GET /api/projects` | Owner/editor | Returns `{"projects":[...]}` with the caller's `role` and `selected` state. |
| `POST /api/projects` | Any active user | `{name,description?}`. Creates filesystem, owner membership, and project; returns `201`. Name is 1–100 characters; description is at most 2000. |
| `GET /api/projects/{uuid}` | Owner/editor | Project metadata, including archive retention fields when archived. |
| `PATCH /api/projects/{uuid}` | Owner/editor | `{name? , description?}`; at least one field. UUID/storage path is immutable. |
| `POST /api/projects/{uuid}/archive` | Owner | Empty JSON object. Soft archive, fixed seven-day retention metadata, clears all selections. Idempotent. |
| `POST /api/projects/{uuid}/restore` | Owner | Empty JSON object. Restores to active and clears archive timestamps. Idempotent. Restore is permitted after seven days if purge has not happened. |
| `POST /api/projects/{uuid}/purge` | Owner | Empty JSON object. Permanently removes data and metadata after retention; `204`. |
| `DELETE /api/projects/{uuid}` | Owner | Alias for purge; `204`. Active projects cannot be deleted with this operation. |
| `POST /api/projects/{uuid}/select` | Owner/editor | Empty JSON object. Prepares the Pi/SysON runtimes and selects this active project, replacing the user's previous selection. |
| `GET /api/workspace` | Active user | Returns selected project and `/syson/...edit`, `/pcbjam/padstack/projects/<uuid>/`, `/pi/` URLs. |
| `GET /api/projects/{uuid}/sync` | Owner/editor | Returns model sync state (`pending/synced/conflict/error/resolution_pending`) and conflict details. |
| `POST /api/projects/{uuid}/sync/resolve` | Owner/editor | `{action:"keep_file"|"keep_syson"|"save_merged",text?}`; writes conflict resolution for the sync service. |
| `GET /api/projects/{uuid}/members` | Owner/editor | Returns user ID/email/status, membership role, and creation time. |
| `POST /api/projects/{uuid}/members` | Owner | `{email,role:"editor"}` (or `user_id`). Target must already exist and be active. Adding an existing editor is idempotent. |
| `PATCH /api/projects/{uuid}/members/{user_uuid}` | Owner | `{role:"editor"}`. Validates an existing active editor. Ownership transfer/demotion is not supported. |
| `DELETE /api/projects/{uuid}/members/{user_uuid}` | Owner | Removes an editor and that member's selection; `204`. The owner cannot be removed. |

## Tests

```sh
go test ./...
go test -race ./...
go vet ./...
CGO_ENABLED=0 go build -trimpath -o /dev/null ./cmd/padstack-control
```

The suite drives real HTTP handlers with cookie jars and temporary SQLite/project/mail directories. It covers exact allowlist behavior, denied registration, OTP hashing/expiry/reuse/attempt/send limits, verification, reset, opaque/tampered/expired sessions, CSRF/Origin checks, cookie attributes, admin authorization and invariants, project CRUD/ACL/membership/selection, archive/restore/retention/purge, creation rollback and collisions, and nested/project-root symlink containment.

## Deliberate limitations and operational notes

- Session/token-based app proxy and dashboard integration are deployed in LXC 104 behind LXC 100/emailserver nginx; Git Basic Auth is retired.
- Password login has Argon2 cost and generic errors but no IP-based login throttling or account lockout. Apply rate limits at the trusted reverse proxy as defense in depth. OTP sending and OTP comparisons are rate limited by the service.
- Runtime brokers enforce project selection and return only their configured private ports; control enforces user/project membership before proxying. No off-box backup, automatic purge, or five-warm-SysON capacity guarantee is included.
- SQLite uses WAL, foreign keys, a busy timeout, and one serialized connection. This is intended for a single control-plane process, not multiple replicas sharing one database.
- SMTP calls occur in the auth request path. A slow SMTP server can delay a generic response up to connection/request deadlines; there is no durable mail queue.
- Filesystem and SQLite changes cannot be fully atomic across process/power failure. Normal creation errors clean up only newly created paths, and purge holds a DB transaction to prevent restore races. A crash can still leave an unregistered new directory or archived metadata whose files were already unlinked; no reconciler is currently implemented.
- No periodic deletion, backup, mail-queue, or database-vacuum jobs are provided. Expired session rows are removed when presented, and old OTPs are superseded, but long-term database maintenance is an operator responsibility.
- OTPs are six digits and protected by expiry, single use, and comparison/send limits. For stronger secret separation, supply `PADSTACK_OTP_SECRET` from the deployment secret manager rather than relying on the generated database-resident key.
- Project ownership transfer, user deletion, custom member roles, and automatic purge are not implemented.
