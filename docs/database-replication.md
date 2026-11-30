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
an isolated local PostgreSQL container and synthetic data. Application integration
and full-project verification are in progress.
