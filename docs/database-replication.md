# PostgreSQL / SQLite journal replication

Approved scope: one backend writer, a durable local operation journal, asynchronous
replication, startup replay, automatic failover and recovery. Direct database
writes bypassing the backend are unsupported. Production deployment is outside
this task.

Implementation decisions:

- Capture concrete row images (including generated IDs) using transaction-local
  database triggers. Flush the complete change batch to local durable storage
  before committing PostgreSQL. SQL execution before that point is preparation
  inside an uncommitted transaction; validation errors and rollbacks leave no
  journal entry. Prepared batches with an uncertain outcome are completed on
  recovery, even if the original caller saw an error.
- SQLite fallback commits its data changes and journal batch in one transaction.
- Each destination records the batch ID atomically with its changes. Ordered
  replay is idempotent. Never replay external HTTP/message/storage side effects.
- Serialize application SQL transactions to preserve a single replay order.
  Standalone statements are implicit transactions; result sets are buffered so
  callers can issue another query without holding an implicit transaction open.
- The initial snapshot and its completion metadata commit atomically. Later
  startups replay pending batches before migrations or serving requests.

Core verification: PostgreSQL 18 / SQLite integration tests and the Go race
checker pass for normal replication, failover catchup, offline inserts/updates/
deletes, cascades and composite keys, rollback, durable prepare before source
commit, duplicate replay, restart, journal-write failure, replay failure,
interrupted snapshot, sequence high-water marks, schema mismatch and source
identity mismatch. `go vet ./internal/database/replica` passes. These checks used
an isolated local PostgreSQL container and synthetic data. Application integration, `go test ./...`, `go test -race ./...`, and
`go vet ./...` also pass with the integration DSN enabled. Final checks follow
any subsequent fixes.

Self-review findings addressed: uncertain commits now have an explicit sentinel
error. Photo append/replace retains uploaded objects when recovery may still
reference them. Fault injection tests verify both paths. Added a subprocess test
that exits immediately after a durable journal prepare without closing either
database; a fresh process replays the pending batch successfully. Added concurrent
background replication coverage under the race checker. Runtime-derived settings
are reloaded after recovery, with normal validation/application hooks. Startup
and recovered uncertain writes invalidate client sync counters. Recovery hooks
run outside the database gate to preserve the config-mutex/database lock order.

The implementation keeps existing database modes unless `CLINIC_DB_BACKUP_PATH`
is set. Existing PostgreSQL and SQLite drivers are reused; no new production
dependency was added. Transaction preparation uses uncommitted source SQL and row
capture, then a local durable flush before source commit. This avoids replacing
all business services with a new command API. Journal replay is idempotent;
separate HTTP submissions are not deduplicated. An uncertain request must be
reconciled before retry, as described in API.md. Some external side effects
normally performed after a successful request (such as immediate notifications)
are not reconstructed by database replay. Retained objects from an uncertain
photo replacement may require later orphan cleanup.

## Final verification (2026-11-30)

- `go test ./...`, `go test -race ./...`, and `go vet ./...`: passed with
  `CLINIC_REPLICA_TEST_DSN` pointing to an isolated PostgreSQL 18 container.
  Integration tests create/remove their own schemas and use synthetic data.
- Full clinic-schema integration covers startup, PostgreSQL-unavailable startup,
  offline ticket creation/approval, sessions, announcements, JSON business
  history, recovery, ownership locking, recovered settings, and retained photo
  objects. Mixed UTC/UTC+8/UTC-8 session expiration is covered separately.
- Final source built with CGO using Go 1.26.8 on Alpine. The Dockerfile image
  build also succeeded; no image was pushed or deployed.
- Both compose files pass `docker compose config --quiet` with the example
  environment and synthetic placeholder credentials. PostgreSQL readiness no
  longer blocks an initialized dev backend from starting in SQLite mode.
- A separate self-review examined commit ambiguity, source/backup ordering,
  marker retirement, restart/snapshot atomicity, SQL placeholder semantics,
  external-object compensation, runtime cache refresh, and timestamp offsets.
  Findings were fixed and affected checks rerun. This is self-review, not human
  approval to deploy.

Existing deployment environments remain unchanged until the backup path is set.
The compose examples mount `/app/data` as persistent `backenddata`; production
quadlets need their own persistent mount before enabling it. No production
operations were performed. Production schema compatibility and workload
performance have not been verified. Single-writer ownership and direct-SQL
limitations remain as documented in CONFIGURATION.md.

For future integration runs, set `CLINIC_REPLICA_TEST_DSN` to a disposable
PostgreSQL database and run `go test -race ./internal/database/replica ./internal/app`.
Without that variable, PostgreSQL integration tests skip; the remaining tests run.
