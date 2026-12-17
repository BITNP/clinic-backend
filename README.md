# clinic-backend

`clinic-backend` is the HTTP API server and background worker service for the computer clinic management system, written in Go with Gin, GORM, Redis, S3-compatible object storage (RustFS), and Eino LLM agents.

It serves three traffic surfaces from a single binary on `:8080`:

1. **Admin and Staff API (`/api/admin/*`, `/login`, `/logout`, `/api/user`, `/api/users/me`)**: Session- and Bearer-authenticated endpoints used by `clinic_admin_frontend` for ticket processing, repair workflows, photo attachments, scheduling, campus and room management, user booking bans, business audit journals, runtime configuration, and LLM model pool administration.
2. **Customer and Client API (`/api/tickets/*`, `/api/service-dates/*`, `/api/campuses/*`, `/api/rooms/*`, `/api/announcements/*`, `/api/wechat/*`, `/api/downloads/*`)**: HMAC/API-key authenticated endpoints (plus legacy Django-compatible `/api/wechat/*`, `/api/date/*`, `/api/campus/*`, and `/api/announcement/*` routes) used by customer frontends to book appointments, manage tickets, and download the hardware stress-test helper (`multimeter`).
3. **Health, Sync, and Infrastructure Probes (`/healthz`, `/api/sync`, `/api/admin/infrastructure`, `/internal/infrastructure`)**: Liveness and readiness probes, Redis-backed client cache-invalidation counters, and authenticated dependency health snapshots consumed by `clinic-health-monitor` and the admin settings UI.

For a complete reference of every environment variable, `runtime_settings.json` seed key, and database-managed configuration item, see **[CONFIGURATION.md](CONFIGURATION.md)**. For the full HTTP endpoint specification, request/response schemas, and `curl` examples, see **[API.md](API.md)**.

---

## Table of Contents

- [Repository Layout](#repository-layout)
- [Startup Lifecycle and Background Workers](#startup-lifecycle-and-background-workers)
- [Local Development](#local-development)
- [Container and Server Deployment](#container-and-server-deployment)
- [PostgreSQL to SQLite Failover and Replication](#postgresql-to-sqlite-failover-and-replication)
- [Object Storage (RustFS / S3) and Multimeter Downloads](#object-storage-rustfs--s3-and-multimeter-downloads)
- [Data Sync Counters](#data-sync-counters)
- [Outbound Notifications and Reminders](#outbound-notifications-and-reminders)
- [AI Ticket Tagging and the LLM Model Pool](#ai-ticket-tagging-and-the-llm-model-pool)
- [Testing and Seeding](#testing-and-seeding)

---

## Repository Layout

Production code is organized by business domain under `internal/`. Customer ticket submission and staff repair operations live together in `internal/record`, while service dates, work schedules, and shift reminders live together in `internal/scheduling`.

```text
main.go                        # Minimal executable entrypoint; calls internal/app.Run()
cmd/benchseed/                 # Standalone SQLite benchmark dataset and session generator
deploy/rustfs/                 # RustFS bucket/policy provisioning script (init.sh) and operations guide
docs/database-replication.md   # Design and operational details for PostgreSQL-to-SQLite failover
fake/
  fake_cas.go                  # Local fake CAS server (:9999) supporting staff, admin, and superadmin roles
  fake_dingtalk.go             # Local fake DingTalk V2 message-center server (:9998) with request logging
  seed.go                      # Local SQLite sample data seeder (campuses, rooms, schedules, staff, tickets)
scripts/
  dev.sh                       # One-command local development orchestrator
internal/
  app/                         # Application wiring, startup checks, DB/failover setup, routes, graceful shutdown
  agent/                       # Eino OpenAI-compatible chat model factory, session management, and tagger pool
  announcement/                # Clinic announcements and Terms of Service (model, service, handler)
  auth/                        # CAS login/logout, Keycloak Bearer auth, API-key client auth, session storage
  calendar/                    # Timezone-aware calendar date truncation and day-boundary helpers
  changes/                     # Redis-backed per-group data sync counters, middleware, and /api/sync handlers
  config/                      # Database-managed runtime configuration catalog, template embedding, validation
  database/                    # SQL wrapper and internal/database/replica PostgreSQL-to-SQLite failover engine
  httpx/                       # Shared HTTP request parsing, query parameter, and JSON response helpers
  journal/                     # Transactional business event journal (/api/admin/journal)
  legacy/                      # Legacy Django/DRF customer API compatibility (/api/wechat, /api/date, etc.)
  llm/                         # LLM model pool, consumer policies, periodic health checks, graceful switching
  message/                     # Frozen legacy in-process NapCat queue (disabled unless NAPCAT_BASE_URL is set)
  multimeter/                  # Public S3 presigned download handlers for multimeter and dxcompiler.dll
  notification/client/         # Reusable V2 DingTalk message-center HTTP client
  record/                      # Tickets, admin repair actions, Redis action revert window, photos, user bans,
                               # and DingTalk status/reminder workers (handler/, service/, model/)
  room/                        # Campuses (including no-show ban policies) and clinic rooms (handler/, service/, model/)
  scheduling/                  # Service dates, work schedules, and QQ shift reminder workers (handler/, service/, model/)
  staff/                       # Staff directory, roles, and work-year records (handler/, service/, model/)
  storage/                     # S3 client construction, bucket readiness check, object CRUD, and presigning
  tagging/                     # Record problem tags and liquid-metal risk detection (service/, model/, embedded catalogs)
  testutil/                    # Shared test helpers, database harnesses, and request builders
tests/                         # External integration and unit test suites mirroring internal/ package paths
```

When a category inside a module grows beyond three production `.go` files, its files are grouped into `handler/`, `service/`, `model/`, or `client/`. External black-box tests live under `tests/` mirroring `internal/`, while white-box tests that require access to unexported package internals sit beside their owning package. Architectural conventions and coding rules are documented in [AGENTS.md](AGENTS.md).

---

## Startup Lifecycle and Background Workers

When `clinic-backend` starts (`internal/app/run.go`), it validates required infrastructure before opening the HTTP listener on `:8080`:

1. **Storage Configuration Construction**: Validates `S3_*` and `MULTIMETER_S3_*` environment variables and constructs S3 clients for the photo bucket and the executable bucket.
2. **Database Initialization and Failover Recovery**: Opens PostgreSQL or SQLite (`CLINIC_DB_DRIVER` / `CLINIC_DB_DSN`). When `CLINIC_DB_BACKUP_PATH` is set with `postgres`, the backend acquires an exclusive lock on the local SQLite backup, replays any unacknowledged journal batches from a prior run, runs GORM `AutoMigrate` and index creation on both databases, and takes or refreshes a consistent snapshot within `CLINIC_DB_STARTUP_TIMEOUT` (default `2m`).
3. **Runtime Settings Seeding and Migration**: Reads `runtime_settings.json` from the working directory, seeds any missing reserved configuration groups and items into `clinic_config_group` and `clinic_config_item` (applying non-empty legacy environment variables only when creating a missing row for the first time), and migrates any legacy `TAGGER_LLM_*` database items into the LLM model pool.
4. **Redis and S3 Readiness Checks**: Connects to `REDIS_ADDR` (with a 5-second ping deadline) and runs `HeadBucket` against `S3_INTERNAL_ENDPOINT` (or `S3_ENDPOINT` when internal is unset, with a 10-second deadline). If either Redis or the photo bucket is unreachable or unauthorized, the process logs the error and exits with a non-zero status.
5. **Tag Catalog Seeding and Backfill**: Seeds the default record tag and embedded problem-tag catalog into `clinic_record_tag` and backfills any untagged records.
6. **Initial Infrastructure Probe**: Executes one immediate probe of PostgreSQL, SQLite, Redis, and RustFS so `GET /api/admin/infrastructure` and `GET /internal/infrastructure` can serve a complete report as soon as the router starts.
7. **Background Workers**: Starts the following long-running goroutines, all bound to the process shutdown context:
   - **LLM Model Health Monitor**: Periodically probes every model in `/api/admin/llm` with a minimal completion at `LLM_MODEL_HEALTH_CHECK_INTERVAL` (default `1m`) and bumps the `model` sync counter.
   - **Infrastructure Monitor**: Probes PostgreSQL, SQLite, Redis, and RustFS at `INFRA_CHECK_INTERVAL` (default `20s`) and bumps the `infra` sync counter.
   - **Database Replication & Recovery Watcher**: When SQLite failover is enabled, replays committed batches every `CLINIC_DB_SYNC_INTERVAL` (default `30s`), switches to SQLite on PostgreSQL connection loss, and reloads runtime settings plus bumps all Redis sync counters after PostgreSQL recovery.
   - **Service-Date QQ Reminder Worker**: Scans every minute (and once at startup) for upcoming shifts with pending tickets and ended shifts with unfinished work orders, delivering private QQ reminders to scheduled admins through `message-gateway`.
   - **DingTalk Ticket Notification & Reminder Worker**: Polls every `DINGTALK_REMINDER_POLL_INTERVAL` (default `1m`, plus immediate wakeups on ticket state transitions) to deliver customer ticket status notifications and pre-shift arrival reminders via the DingTalk V2 message center.
   - **Record Tagger Worker**: Consumes queued ticket descriptions and classifies them asynchronously with the active `tagger` LLM policy.
   - **Nightly Record Cleanup Worker**: Runs once at startup and then every midnight in `CLINIC_TIMEZONE` to close expired past-date tickets (`confirmed` tickets become `no_show`, activating campus no-show bans when configured; `arrived` and `in_progress` tickets become `completed`).

On `SIGINT` or `SIGTERM`, the backend stops accepting new HTTP requests and gives the HTTP server and background workers up to 5 seconds each to drain in-flight work before closing Redis and database connections.

---

## Local Development

### Quick Start with `scripts/dev.sh`

`scripts/dev.sh` starts the complete local development environment from a single terminal. If `runtime_settings.json` does not exist yet, the script copies `runtime_settings.example.json` to `runtime_settings.json` (`chmod 600`), exports `.env` if present, starts all required helper services in the background, and runs the backend in the foreground:

```bash
cd clinic-backend
cp .env.example .env   # Fill in S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY, RUSTFS_ACCESS_KEY, RUSTFS_SECRET_KEY
./scripts/dev.sh
```

By default, `scripts/dev.sh` brings up seven components in order:

1. **PostgreSQL 18 (`127.0.0.1:5432`)**: Started via `docker compose up -d db` and waited on with `pg_isready`.
2. **Fake CAS Server (`http://127.0.0.1:9999`)**: Started via `go run fake/fake_cas.go` using the selected `--role` (defaults to `admin`, which logs in as `manual-admin`).
3. **Fake DingTalk Message Center (`http://127.0.0.1:9998`)**: Started via `go run fake/fake_dingtalk.go` when `DINGTALK_BASE_URL` points at `127.0.0.1:9998` or `localhost:9998`. It prints every received token, send, and status request to the terminal with secrets redacted.
4. **Redis (`127.0.0.1:6379`)**: Started in a Docker container (`clinic-dev-redis`), falling back to a host `redis-server` binary if Docker cannot pull or run the image.
5. **RustFS + Bucket Provisioning (`127.0.0.1:9000` / console `:9001`)**: Started via `docker compose up -d rustfs` followed by `docker compose run --rm rustfs-init` whenever `S3_INTERNAL_ENDPOINT` (or `S3_ENDPOINT`) resolves to `localhost`, `127.0.0.1`, or `0.0.0.0`.
6. **`message-gateway` (`http://127.0.0.1:8081`) and `fake-napcat` (`http://127.0.0.1:3001`)**: Started via `go run ./cmd/message-gateway` and `go run ./cmd/fake-napcat` from `../message-gateway` (requires `../message-gateway/.env` and `../message-gateway/accounts.json`). Sent QQ messages can be inspected at `curl http://127.0.0.1:3001/_messages`.
7. **Backend (`http://127.0.0.1:8080`)**: Started in the foreground with `go run .` so all Gin route registrations and request logs stream directly to your terminal. Pressing `Ctrl-C` stops the backend and cleans up all helper processes started by the script.

#### `scripts/dev.sh` Options

| Flag | Effect |
| --- | --- |
| `--role staff\|admin\|superadmin` | Selects the fake CAS identity presented on `/login`: `manual-staff` (`staff`), `manual-admin` (`admin`, default), or `manual-superadmin` (`superadmin`). |
| `--no-postgres` | Skips starting the bundled PostgreSQL container (use when connecting to an external PostgreSQL instance or when `CLINIC_DB_DRIVER=sqlite`). |
| `--no-cas` | Skips starting `fake/fake_cas.go` (reuses an already-running CAS server). |
| `--no-dingtalk` | Skips starting `fake/fake_dingtalk.go`. |
| `--no-redis` | Skips starting Redis (assumes Redis is already listening on `REDIS_ADDR`). |
| `--no-storage` (or `--no-rustfs`) | Skips starting and provisioning the local RustFS container (use when storage is already running or points at an external S3 endpoint). |
| `--no-message-gateway` (or `--no-napcat`) | Skips starting `message-gateway`. |
| `--no-fake-napcat` | Skips starting the fake OneBot server (`cmd/fake-napcat`) so `message-gateway` can connect to a real NapCat instance instead. |
| `--fake-napcat` | Explicitly enables `cmd/fake-napcat` (already enabled by default). |

Start the admin frontend in a separate terminal:

```bash
cd ../clinic_admin_frontend
pnpm dev   # Serves the UI on http://localhost:5173 and proxies /api, /login, /logout to :8080
```

See [CONFIGURATION.md — Local Development](CONFIGURATION.md#local-development) for the full list of default environment variables exported by `scripts/dev.sh`, log file paths under `/tmp/clinic-dev`, and manual step-by-step startup commands.

---

## Container and Server Deployment

### 1. Local Docker Compose Stack (`docker-compose.yml`)

`docker-compose.yml` builds the backend from source and runs it alongside PostgreSQL 18 (`db`), Redis (`redis`), RustFS (`rustfs`), and the one-shot bucket provisioner (`rustfs-init`). The backend container joins both the default Compose network and the external `message-gateway` network.

```bash
# Ensure the external message-gateway network exists first (created by ../message-gateway)
docker network inspect message-gateway >/dev/null 2>&1 || docker network create message-gateway

cd clinic-backend
cp .env.example .env
cp runtime_settings.example.json runtime_settings.json
# Edit .env to set non-empty S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY,
# RUSTFS_ACCESS_KEY, and RUSTFS_SECRET_KEY values.
docker compose up --build -d
```

To pull the pre-built image from GitHub Container Registry (`ghcr.io/bitnp/clinic-backend:latest`, published by `.github/workflows/docker-publish.yml` on pushes to `master` and `v*` tags) instead of building locally:

```bash
docker compose up -d --pull always
```

To run the backend image as a standalone container against existing Redis, S3, and database services, pass a populated `.env` file and mount `runtime_settings.json` (plus `/app/data` if SQLite failover is enabled):

```bash
docker run -d --name clinic-backend -p 8080:8080 \
  --env-file .env \
  -v "$PWD/runtime_settings.json:/app/runtime_settings.json:ro" \
  -v clinic-backend-data:/app/data \
  ghcr.io/bitnp/clinic-backend:latest
```

> **Note:** A standalone container cannot start with `-e CLINIC_API_KEY=...` alone. `REDIS_ADDR`, `S3_ENDPOINT`, `S3_BUCKET`, `S3_REGION`, `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY`, and `/app/runtime_settings.json` are mandatory startup dependencies verified before the HTTP server opens `:8080`.

### Deploy to a Server

`docker-compose.prod.yml` is a standalone production Compose stack designed for servers that cannot reach Docker Hub or GHCR directly and already run PostgreSQL on the host (`host.containers.internal:5432`). It runs:

- `redis` (`redis:7-alpine`, internal `:6379`, persisted in `redisdata`)
- `rustfs` (`rustfs/rustfs`, internal `:9000` and host loopback `127.0.0.1:9000` / `127.0.0.1:9001`, persisted in `rustfsdata`)
- `rustfs-init` (`rustfs/rc`, one-shot bucket and IAM user provisioner)
- `backend` (`ghcr.io/bitnp/clinic-backend`, internal `:8080`, persisted backup journal in `backenddata` at `/app/data`)
- `health-monitor` (`ghcr.io/bitnp/clinic-health-monitor`, internal `:8082`, polls backend and frontend health and sends QQ alerts via `message-gateway`)
- `admin-frontend` (`ghcr.io/bitnp/clinic_admin_frontend`, Caddy on host port `${ADMIN_FRONTEND_PORT:-5173}` proxying `/api`, `/login`, and `/logout` to `http://backend:8080`)

Every service in `docker-compose.prod.yml` sets `pull_policy: never` so Compose only uses images loaded from a local tarball. Never run `docker compose pull` or `docker compose up --pull always` on the air-gapped server.

#### Packaging and Deploying `docker-compose.prod.yml`

On a machine with registry access:

```bash
cd clinic-backend
cp .env.example .env
chmod 600 .env
cp runtime_settings.example.json runtime_settings.json
chmod 600 runtime_settings.json
# Populate .env with production secrets (CLINIC_API_KEY, CLINIC_MONITOR_TOKEN,
# S3_*, RUSTFS_*, MAINTAINER_QQ_IDS, MESSAGE_GATEWAY_ACCOUNT_TOKEN, CAS_SERVER_URL, APP_BASE_URL)

set -a
source .env
set +a

docker pull ghcr.io/bitnp/clinic-backend:${BACKEND_IMAGE_TAG:-latest}
docker pull ghcr.io/bitnp/clinic_admin_frontend:${ADMIN_FRONTEND_IMAGE_TAG:-latest}
docker pull ghcr.io/bitnp/clinic-health-monitor:${HEALTH_MONITOR_IMAGE_TAG:-latest}
docker pull redis:7-alpine
docker pull rustfs/rustfs:${RUSTFS_IMAGE_TAG:-latest}
docker pull rustfs/rc:${RUSTFS_CLI_IMAGE_TAG:-v0.1.36}
docker pull ghcr.io/bitnp/message-gateway:${MESSAGE_GATEWAY_IMAGE_TAG:-latest}

docker save -o clinic-images.tar \
  ghcr.io/bitnp/clinic-backend:${BACKEND_IMAGE_TAG:-latest} \
  ghcr.io/bitnp/clinic_admin_frontend:${ADMIN_FRONTEND_IMAGE_TAG:-latest} \
  ghcr.io/bitnp/clinic-health-monitor:${HEALTH_MONITOR_IMAGE_TAG:-latest} \
  redis:7-alpine \
  rustfs/rustfs:${RUSTFS_IMAGE_TAG:-latest} \
  rustfs/rc:${RUSTFS_CLI_IMAGE_TAG:-v0.1.36} \
  ghcr.io/bitnp/message-gateway:${MESSAGE_GATEWAY_IMAGE_TAG:-latest}

sha256sum clinic-images.tar > clinic-images.tar.sha256
```

Copy `clinic-images.tar`, `docker-compose.prod.yml`, `.env`, `runtime_settings.json`, `deploy/rustfs/`, and the `message-gateway` deployment files (`docker-compose.yml`, `.env`, `accounts.json`) to the server, load the tarball with `docker load -i clinic-images.tar`, start `message-gateway` first (so the external `message-gateway` network exists), and then start `docker-compose.prod.yml`:

```bash
docker load -i clinic-images.tar
cd message-gateway && docker compose up -d --no-build
cd .. && docker compose -f docker-compose.prod.yml up -d
```

> **Note on Production Server (`ssh server`):** If the target host runs rootless Podman with systemd user units / Quadlets rather than Docker Compose, load uploaded image tarballs with `podman load -i /tmp/<name>.tar`, verify with `podman image exists`, and manage services via `systemctl --user`. Ensure `/app/data` and `/app/runtime_settings.json` are mounted persistently in the backend container unit.

---

## PostgreSQL to SQLite Failover and Replication

When `CLINIC_DB_DRIVER=postgres` and `CLINIC_DB_BACKUP_PATH` is set to a non-empty file path (for example `data/clinic-backup.db` in `.env.example`), the backend enables automatic PostgreSQL-to-SQLite replication and failover (`internal/database/replica`). When `CLINIC_DB_BACKUP_PATH` is empty, the backend runs against PostgreSQL alone and does not create a SQLite backup.

### How Replication and Failover Work

- **Single-Writer Serialization and Durable Journal**: All managed SQL transactions are serialized through the replication coordinator. Every application write captures concrete row-level mutations with explicit primary keys. Before committing on PostgreSQL, the backend flushes the mutation batch into the local SQLite journal (`synchronous=FULL`, WAL mode). A write is never acknowledged to the caller without a durable journal entry.
- **First Startup vs Subsequent Startups**: PostgreSQL must be reachable when initializing a new backup file so the backend can run migrations and take an initial consistent snapshot of all managed tables (`databaseModels()`). On later startups, pending journal batches are replayed before schema migrations run. If PostgreSQL is down during a later startup and a valid completed snapshot with matching schema signature exists on disk, the backend starts directly on SQLite using the snapshot plus any pending journal batches.
- **Runtime Failover and Recovery**: If a PostgreSQL connection error occurs during operation (ordinary SQL validation or constraint errors do not trigger failover), the coordinator aborts or finishes the current operation, catches SQLite up with any unapplied journal batches, and switches active traffic to SQLite. A background worker (`CLINIC_DB_SYNC_INTERVAL`, default `30s`) probes PostgreSQL, replays accumulated SQLite batches back to PostgreSQL in order using idempotent replay IDs, drains the remaining tail, switches traffic back to PostgreSQL, reloads database-managed runtime settings, and bumps all Redis sync counters.
- **Health and Readiness Reporting**:
  - `GET /healthz` pings Redis and, when failover is enabled, checks the active database (`database.active` is `"postgres"` or `"sqlite"`, plus `pending_batches`). If failover is disabled (`CLINIC_DB_BACKUP_PATH` is empty), `/healthz` only reports `{"status": "ok"}`.
  - `GET /api/admin/infrastructure` (admin session) and `GET /internal/infrastructure` (`Authorization: Bearer <CLINIC_MONITOR_TOKEN>`) return the latest background probe snapshot (`postgres`, `sqlite`, `redis`, `rustfs` with per-component `status` and `in_use` flags, `database_ready`, and `checked_at`).

See [CONFIGURATION.md — PostgreSQL Failover to SQLite](CONFIGURATION.md#postgresql-failover-to-sqlite) and [docs/database-replication.md](docs/database-replication.md) for operational constraints, file locking, and recovery guarantees.

---

## Object Storage (RustFS / S3) and Multimeter Downloads

Object storage is a mandatory startup dependency used for two distinct purposes:

1. **Ticket Photo Attachments (`S3_BUCKET`)**: Stores customer and staff repair photos in a private bucket (`clinic-photos-dev` locally, `clinic-photos` in production). Maximum photo count per record (`RECORD_PHOTO_MAX_COUNT`, default `9`) and maximum file size (`RECORD_PHOTO_MAX_SIZE_BYTES`, default `10485760` bytes / 10 MiB) are database-managed runtime settings.
2. **Stress-Test Helper Binaries (`MULTIMETER_S3_BUCKET`)**: Stores the `multimeter` hardware inspector executables and `dxcompiler.dll` in a private bucket (default `clinic-executable`).
   - `GET /api/downloads/stress-test-helper/download` resolves the caller's platform (`windows`/`linux`, `amd64`/`arm64`), verifies the object exists under `multimeter/latest/` via `HeadObject` on `S3_INTERNAL_ENDPOINT`, and returns a presigned `GetObject` URL signed with `S3_ENDPOINT`.
   - `GET /api/downloads/stress-test-helper/dxcompiler` verifies `dxcompiler/dxcompiler.dll` via `HeadObject` and returns a presigned `GetObject` URL.
   - If the object is missing or storage credentials lack permission, the endpoints return `503 Service Unavailable` rather than issuing a broken download URL.

### Internal `storage.Service` Go API

Business services receive `*storage.Service` via dependency injection in `internal/app/run.go`:

```go
// Upload an object (requires io.ReadSeeker; overwrites existing key; returns ETag)
etag, err := storageSvc.Put(ctx, key, bytes.NewReader(data), int64(len(data)), "image/jpeg")

// Stream an object download (always close object.Body; returns storage.ErrObjectNotFound if missing)
object, err := storageSvc.Get(ctx, key)
if err != nil {
    return err
}
defer object.Body.Close()

// Inspect object metadata (Size, ContentType, ETag) without downloading the body
meta, err := storageSvc.Head(ctx, key)

// Delete an object (idempotent; deleting a non-existent key succeeds)
err := storageSvc.Delete(ctx, key)

// Presign browser upload/download URLs (uses S3_ENDPOINT and S3_PUT_URL_TTL / S3_GET_URL_TTL)
putReq, err := storageSvc.PresignPut(ctx, key, "image/jpeg")
getReq, err := storageSvc.PresignGet(ctx, key)
```

> **Security Rule:** Presigned URLs only bind a bucket, object key, HTTP method, and expiration (`ExpiresAt`). Handlers and services must authenticate the user, verify ticket ownership or staff permissions, and derive object keys from trusted database identifiers before calling `PresignPut` or `PresignGet`. Never sign an arbitrary client-supplied key.

---

## Data Sync Counters

To avoid unnecessary polling of large list endpoints, the backend maintains a monotonically increasing integer counter in Redis (`clinic:sync:<group>`) for each of the **11** data groups defined in `internal/changes/sync_service.go`:

| Group | Redis Key | Incremented When |
| --- | --- | --- |
| `record` | `clinic:sync:record` | Customer tickets are created/updated/deleted (`/api/tickets`, `/api/wechat`), staff perform record transitions/edits/photo changes/reverts (`/api/admin/records`), the AI tagger assigns a tag, or nightly cleanup closes expired records. |
| `room` | `clinic:sync:room` | Campuses (`/api/admin/campuses`) or clinic rooms (`/api/admin/rooms`) are created, updated, or deleted. |
| `work_schedule` | `clinic:sync:work_schedule` | Work schedules, weekday slots, or assigned staff (`/api/admin/work-schedules`) are created, updated, or deleted. |
| `service_date` | `clinic:sync:service_date` | Service dates (`/api/admin/service-dates`) are created, updated, or deleted. |
| `staff` | `clinic:sync:staff` | Staff accounts (`/api/admin/staff`) are created, updated, or deleted, or a staff member is upserted during CAS or Keycloak login. |
| `announcement` | `clinic:sync:announcement` | Announcements (`/api/admin/announcements`) are created, updated, or deleted. |
| `config` | `clinic:sync:config` | Configuration groups or items (`/api/admin/config`) are created, updated, or deleted. |
| `journal` | `clinic:sync:journal` | Business journal events are recorded (record actions, campus writes, configuration updates, service-date reminder events, or DingTalk notification events). |
| `model` | `clinic:sync:model` | LLM models or consumer policies (`/api/admin/llm`) are modified, or a periodic LLM model health-check round completes. |
| `infra` | `clinic:sync:infra` | A periodic background infrastructure probe round (`infraMonitor.Probe`) completes. |
| `dingtalk` | `clinic:sync:dingtalk` | A DingTalk token acquisition or message delivery attempt is recorded, or the active DingTalk configuration changes. |

In addition, when PostgreSQL recovers from SQLite fallback, the backend bumps every group in the snapshot so connected clients refresh any state that was replayed during recovery.

Clients fetch all 11 counters from `GET /api/sync` (or its historical alias `GET /api/admin/sync`) and read the recommended polling interval (`SYNC_POLL_INTERVAL`, default `10s`) from `GET /api/sync/config` (or `GET /api/admin/sync/config`). Counter updates are best-effort: if Redis fails during a bump, the error is logged without failing the underlying HTTP mutation.

---

## Outbound Notifications and Reminders

The backend uses two completely separate outbound notification channels:

### 1. Admin Shift Reminders via `message-gateway` (QQ)

The scheduling reminder worker (`internal/scheduling/service`) notifies `admin` and `superadmin` staff assigned to an enabled work schedule matching a service date's weekday, room, and date range via private QQ messages sent through `message-gateway`:

- **Pre-Shift Approval Reminders (`kind = 'start'`)**: Sent at each configured duration in `SERVICE_DATE_REMINDER_LEAD_TIMES` (default `5h,3h`) before the service window starts whenever the service date still has `pending` tickets awaiting review. The template variable `{{.LeadTime}}` renders the actual remaining time until shift start rounded down to the minute.
- **Post-Shift Completion Reminders (`kind = 'end'`)**: Sent once per service date and assigned admin after `SERVICE_DATE_COMPLETION_REMINDER_DELAY` (default `30m`) has elapsed since the service window ended, provided tickets remain in unfinished states (`pending`, `confirmed`, `arrived`, or `in_progress`). `{{.LeadTime}}` renders the configured completion delay.

Reminder jobs are persisted in `clinic_service_date_reminder` and retried with exponential backoff up to 8 attempts. All reminder switches, lead times, templates, and `MESSAGE_GATEWAY_*` connection settings are database-managed items in the `reminder` group and take effect on the next worker cycle or send without restarting the backend.

### 2. Customer Ticket Notifications and Reminders via DingTalk V2 Message Center

Customer notifications (`internal/record/service` and `internal/notification/client`) are sent directly to the ticket owner's DingTalk user ID (`record.user`) through the V2 DingTalk message-center API and never pass through `message-gateway`:

- **Immediate Status Notifications**: Queued in `clinic_record_dingtalk_notification` and sent when a ticket transitions to `confirmed` (using `DINGTALK_TEMPLATE_CONFIRMED`, or `DINGTALK_TEMPLATE_TRANSFER` with title `工单转诊` when confirmation changes the clinic room), `rejected` (`DINGTALK_TEMPLATE_REJECTED`), `referred` (`DINGTALK_TEMPLATE_REFERRED`), or `no_show` (`DINGTALK_TEMPLATE_NO_SHOW` when the room's campus has `no_show_ban_policy.enabled = true`, or `DINGTALK_TEMPLATE_NO_SHOW_NO_BAN` when disabled).
- **Pre-Shift Arrival Reminders**: When `DINGTALK_NOTIFY_ENABLED=true`, the worker scans every `DINGTALK_REMINDER_POLL_INTERVAL` (default `1m`) for `confirmed` tickets whose service window starts within `DINGTALK_REMINDER_LEAD_TIME` (default `30m`), persists one job per ticket and service window in `clinic_record_dingtalk_reminder`, and sends `DINGTALK_TEMPLATE_REMINDER`.

All `DINGTALK_*` credentials, switches, redirect overrides (`DINGTALK_REDIRECT_ENABLED` / `DINGTALK_REDIRECT_RECEIVER`), and templates are database-managed items in the `dingtalk` group.

---

## AI Ticket Tagging and the LLM Model Pool

When a customer creates or updates a ticket description, `internal/tagging/service` queues an asynchronous tagging job processed by Eino chat models (`internal/agent`):

- **Model Pool and Consumer Policy (`/api/admin/llm`)**: Superadmins configure OpenAI-compatible LLM models (endpoint, API key, model identifier, `context_window`, `timeout_seconds`, and optional `reasoning_effort`) and assign an ordered model list to the `tagger` policy. If the `tagger` policy is empty, automatic tagging is disabled.
- **Dual Session Pools**: For the active model, the backend maintains `TAGGER_AGENT_POOL_SIZE` (default `4`) prewarmed chat sessions for the **record problem tagger** (classifying tickets into the database tag catalog) and another `TAGGER_AGENT_POOL_SIZE` sessions for the **liquid-metal risk tagger** (detecting liquid-metal thermal-paste risk from the embedded hardware catalog). Each session keeps its system prompt as a stable prefix for provider prompt caching and automatically resets when token usage reaches the model's `context_window`.
- **Health Checks and Graceful Switching**: Every `LLM_MODEL_HEALTH_CHECK_INTERVAL` (default `1m`), the backend probes all configured models. The switcher selects the highest-priority model in the `tagger` policy whose latest health verdict is not `down`. Planned configuration or policy edits build the new session pools first and wait for in-flight tagging jobs to finish before swapping generations; if the active model fails a health check, failover to the next healthy model is immediate.

---

## Testing and Seeding

Run the standard test suite (unit and package integration tests use local SQLite and in-memory/test doubles):

```bash
cd clinic-backend
go test ./...
go vet ./...
```

Run the opt-in RustFS S3 storage integration test against a live RustFS instance (requires an existing bucket where the test credentials can read/write `temporary/`):

```bash
STORAGE_TEST_ENDPOINT=http://127.0.0.1:9000 \
STORAGE_TEST_BUCKET=clinic-photos-dev \
STORAGE_TEST_REGION=us-east-1 \
STORAGE_TEST_ACCESS_KEY_ID=your-access-key \
STORAGE_TEST_SECRET_ACCESS_KEY=your-secret-key \
go test ./tests/storage -run TestRustFSIntegration -v
```

Seed sample local SQLite data (`clinic.db` with campuses, rooms, service dates, work schedules, staff accounts, announcements, and sample tickets):

```bash
go run fake/seed.go
```

Generate a 200-record SQLite benchmark database and session state file (`../clinic-benchmark/data/new_state.json`):

```bash
go run ./cmd/benchseed
```
