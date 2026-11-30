# Infrastructure status and monitoring

Approved scope: one shared read-only collector for PostgreSQL, SQLite, Redis,
and RustFS connectivity and selection; admin and independent machine routes;
optional infrastructure alerts in clinic-health-monitor. Existing health and
frontend checks remain unchanged. Production deployment is not part of this work.

The app owns the collector and lifecycle wiring. Physical connections are probed
concurrently with a shared two-second deadline. The replication manager exposes
a gate-protected readiness inspection, with no SQL, replay, or failover side
effects. Selection and connectivity are separate; probe success does not prove
that a future write will commit or a backup is caught up. RustFS checks access
to the photo bucket, not arbitrary S3 buckets or write permissions.

The machine route uses CLINIC_MONITOR_TOKEN without querying accounts, Redis,
or a database. Empty configuration disables it. Existing admin authentication
and RequireAdmin protect the user-facing route. Responses omit raw errors and
secrets and use no-store caching. The internal URL still follows the backend's
existing ingress; its path name does not provide network isolation.

Monitor integration parses the component contract, distinguishes fallback
and lost redundancy from unavailable service, and applies failure/recovery
thresholds to severity changes. Backend and frontend HTTP checks remain separate
targets. The monitor's own health endpoint remains process liveness only.

Verification: full backend tests and vet passed with PostgreSQL integration
enabled against a disposable local container. App and replication race tests
passed, including gate contention, blocked journal replay despite both physical
connections being up, recovery readiness, and proof that inspection does not
switch databases. Authorization tests cover admin/superadmin/staff, invalid and
missing machine credentials, and the disabled machine route. Real SQLite and
the S3 SDK are exercised against an authenticated HeadBucket test server;
forbidden storage access and Redis errors are reported without raw details.
No external messages were sent by tests. Separate self-review covers readiness
locking, context handling, token isolation, and response confidentiality.

The backend Compose examples pass CLINIC_MONITOR_TOKEN to the backend and, in
the production example, the monitor. MONITOR_INFRASTRUCTURE_URL is an optional
extra target, never a replacement for the existing backend/frontend targets.
Both settings are documented in each service's environment example. Existing
private environments are not automatically changed; production quadlets require
their own environment updates and restarts. Both backend Compose configurations
validate with synthetic credentials and the infrastructure settings enabled.
