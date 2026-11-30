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

## Live outage follow-up (2026-11-30)

The existing local `.env` did not contain `CLINIC_DB_BACKUP_PATH`, so the dev
launcher selected the original PostgreSQL-only connection. Updating the example
environment had not enabled replication for this checkout. Added the backup path
to the ignored local environment without changing its other settings. Startup
now explicitly logs PostgreSQL-only, SQLite-only, or enabled failover mode; the
enabled message includes the active database and resolved backup path.

`TestDatabaseRuntimeLiveContainerOutage` keeps the runtime, worker, SQL handle,
and PostgreSQL pool alive while forcibly stopping its own disposable PostgreSQL
container. It exercises announcement HTTP handlers, health reporting, reminder
discovery/claim/tracking, DingTalk reminder discovery/claim, and LLM model queries
during fallback. It then starts PostgreSQL, waits for background recovery, and
verifies the offline write exists in PostgreSQL. Redis is stubbed for this
database-focused test; no external messages are sent.

Run the outage test explicitly with Docker available and the host-compatible
`postgres:18-trixie` image cached locally:

```bash
CLINIC_REPLICA_CONTAINER_TEST=1 go test -race ./internal/app \
  -run '^TestDatabaseRuntimeLiveContainerOutage$' -count=1 -v
```

The test creates and removes its own container and never stops the database
configured by `CLINIC_REPLICA_TEST_DSN`. It uses a fixed host port across restart
because Docker can reassign an automatically published port after a stop/start.

Follow-up verification: the live container outage test passed under `-race`,
including the reminder and model-list paths from the reported errors. Full
`go test ./...` passed with a separate disposable PostgreSQL database, and
`go vet ./...` passed. An earlier full-suite run exposed an unrelated existing
flaky auth fixture: replacing a signature's first character with `0` does not
make it invalid when that character is already `0`. The rerun passed; that test
was left outside this fix. A separate self-review checked configuration loading,
startup diagnostics, container isolation/cleanup, and live recovery assertions.
No existing development or production service was stopped by these checks.

## Legacy-schema startup fix (2026-11-30)

The first initialization on an upgraded database failed while clearing
`clinic_record_tag_prompt`: catalog-wide discovery included that obsolete
PostgreSQL table, but current-model SQLite migrations did not create it. A
regression test reproduced the exact reported error before the fix.

The app now derives replication table/column selection from `databaseModels`,
the same registry used by AutoMigrate. Discovery retains PostgreSQL type, key,
and sequence metadata for selected columns and validates that every expected
table/column exists. It rejects excluded primary-key columns. Obsolete tables
and columns are preserved on PostgreSQL, with no destructive migration. Startup
removes only capture triggers belonging to the replication function before
installing triggers on the current table set, including obsolete triggers left
by a failed snapshot. The schema signature includes the selection policy, so an
older completed backup must be refreshed with PostgreSQL available once.

Regression coverage initializes against an obsolete prompt table and a leftover
column, verifies stale trigger cleanup, writes offline, recovers, and checks
legacy PostgreSQL data remains intact. Discovery tests cover table/column
selection, an unrelated table without a primary key, missing expected schema,
and an excluded primary-key column. The Sonic warning and dependencies are
unchanged as requested.

Verification: `go test ./...`, `go test -race ./internal/app
./internal/database/replica`, and `go vet ./...` passed with a disposable
PostgreSQL 18 database. The opt-in live container outage test also passed under
`-race` after the selection change. Separate self-review checked model/column
selection, primary-key safety, pending-journal ordering, trigger ownership,
signature compatibility, and preservation of legacy source data. The existing
local backup and development PostgreSQL container were not modified by tests.
