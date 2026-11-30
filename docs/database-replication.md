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
