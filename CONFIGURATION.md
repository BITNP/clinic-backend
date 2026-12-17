# Configuration Reference

This document is the authoritative reference for all runtime, environment, and deployment settings in `clinic-backend`.

`clinic-backend` separates configuration into two distinct layers:

1. **Startup Environment Variables (`.env`)**: Process-level settings for database connections, PostgreSQL-to-SQLite failover, Redis, S3 object storage, CAS/Keycloak authentication, and container orchestration. These values are read once from the process environment at startup (`os.Getenv`) and require a process restart to change.
   - *Important:* The Go binary itself does **not** automatically parse `.env` from disk. Docker Compose and `scripts/dev.sh` load `.env` for you; if you invoke `go run .` or `./clinic-backend` directly from a shell, export `.env` first (`set -a; source .env; set +a`).
2. **Database-Managed Runtime Settings (`runtime_settings.json` and `/api/admin/config`)**: Operational parameters—including sync polling intervals, staff session version, ticket undo window, photo upload limits, QQ shift reminders (`message-gateway`), DingTalk customer notifications, LLM tagger concurrency, and health-probe intervals. These are seeded into the database (`clinic_config_group` and `clinic_config_item`) on first startup and are subsequently read and updated live from the database without restarting the backend.

Related documentation:
- Architecture, startup flow, and deployment guide: **[README.md](./README.md)**
- Public HTTP endpoints and `/api/admin/config` & `/api/admin/llm` payloads: **[API.md](./API.md)**
- RustFS provisioning, credential rotation, and backup/restore: **[deploy/rustfs/README.md](./deploy/rustfs/README.md)**
- PostgreSQL-to-SQLite replication internals: **[docs/database-replication.md](./docs/database-replication.md)**

---

## Table of Contents

- [Database-Managed Runtime Settings](#database-managed-runtime-settings)
  - [How Initialization, Seeding, and Live Updates Work](#how-initialization-seeding-and-live-updates-work)
  - [Complete `runtime_settings.json` Template](#complete-runtime_settingsjson-template)
  - [Group 1: `system` (System Configuration)](#group-1-system-system-configuration)
  - [Group 2: `record` (Ticket & Photo Limits)](#group-2-record-ticket--photo-limits)
  - [Group 3: `reminder` (Admin Shift Reminders & `message-gateway`)](#group-3-reminder-admin-shift-reminders--message-gateway)
  - [Group 4: `dingtalk` (Customer DingTalk Message Center)](#group-4-dingtalk-customer-dingtalk-message-center)
  - [Group 5: `llm` (LLM Model Pool Health Checks)](#group-5-llm-llm-model-pool-health-checks)
- [Backend Environment Variables](#backend-environment-variables)
  - [Core, Database, and Timezone](#core-database-and-timezone)
  - [PostgreSQL Failover to SQLite](#postgresql-failover-to-sqlite)
  - [Redis](#redis)
  - [Sessions, CAS, and Keycloak Authentication](#sessions-cas-and-keycloak-authentication)
  - [Object Storage (S3) and Multimeter Downloads](#object-storage-s3-and-multimeter-downloads)
  - [Bundled RustFS Provisioning](#bundled-rustfs-provisioning)
  - [Legacy In-Process Messaging (`NAPCAT_*` / `MESSAGE_*`)](#legacy-in-process-messaging-napcat_--message_)
- [Subsystem Deep Dives](#subsystem-deep-dives)
  - [LLM Model Pool and Tagger Agent](#llm-model-pool-and-tagger-agent)
  - [Outbound QQ Messaging (`message-gateway`)](#outbound-qq-messaging-message-gateway)
  - [DingTalk V2 Message Center and Template Placeholders](#dingtalk-v2-message-center-and-template-placeholders)
  - [Infrastructure Probes and `clinic-health-monitor`](#infrastructure-probes-and-clinic-health-monitor)
- [Docker Compose, Frontend Proxy, and Local Development](#docker-compose-frontend-proxy-and-local-development)
  - [Development Compose Stack (`docker-compose.yml`)](#development-compose-stack-docker-composeyml)
  - [Production Compose Stack (`docker-compose.prod.yml`)](#production-compose-stack-docker-composeprodyml)
  - [Admin Frontend Reverse Proxy](#admin-frontend-reverse-proxy)
  - [Local Development](#local-development)
  - [Storage Integration Tests](#storage-integration-tests)

---

## Database-Managed Runtime Settings

### How Initialization, Seeding, and Live Updates Work

The backend embeds `internal/config/service/data/template.json`, which defines **5 configuration groups** and **37 reserved configuration items**. At every startup, `ConfigService.EnsureRuntimeSettingsWithInitialValues` runs inside a database transaction before HTTP routes or background workers start:

1. **Reading `runtime_settings.json`**: The backend reads `runtime_settings.json` from its current working directory (mounted read-only at `/app/runtime_settings.json` in containers). Start from [`runtime_settings.example.json`](runtime_settings.example.json) and keep `runtime_settings.json` (`chmod 600`, gitignored) beside `.env`.
2. **File Validation**:
   - Every item in `template.json` that does **not** define a built-in template default (8 items: `SYNC_POLL_INTERVAL`, `STAFF_VERSION`, `TAGGER_AGENT_POOL_SIZE`, `RECORD_ACTION_WINDOW`, `RECORD_PHOTO_MAX_COUNT`, `RECORD_PHOTO_MAX_SIZE_BYTES`, `SERVICE_DATE_REMINDER_ENABLED`, and `SERVICE_DATE_REMINDER_LEAD_TIMES`) **must** be present in `runtime_settings.json`.
   - The remaining 29 items have built-in defaults in `template.json`; if omitted from `runtime_settings.json`, they fall back to their template default.
   - Any unknown key in `runtime_settings.json` stops startup with an error, except for five removed legacy tagger keys (`TAGGER_LLM_API_KEY`, `TAGGER_LLM_BASE_URL`, `TAGGER_LLM_MODEL`, `TAGGER_CONTEXT_TOKENS`, `TAGGER_TIMEOUT`), which are silently ignored so older deployment files continue to start cleanly.
   - Every value in `runtime_settings.json` is validated for type and format even if the database row already exists.
3. **First-Time Row Creation Precedence**:
   - If a reserved item **does not exist** in `clinic_config_item` yet, its initial value is chosen from:
     1. A non-empty legacy environment variable with the exact same name (supported for all reserved items except `INFRA_CHECK_INTERVAL` and `LLM_MODEL_HEALTH_CHECK_INTERVAL`), or
     2. The validated value from `runtime_settings.json` (or its `template.json` default if omitted from the file).
   - If a reserved item **already exists** in `clinic_config_item`, its stored `value` is **never overwritten** by `runtime_settings.json` or environment variables. Only its metadata (`display_name`, `unit`, `hint`, `value_type`, `is_required`, `role_level`, `writeonly`, `group_id`, `sort_order`) is synchronized from `template.json`.
4. **Live Updates via `/api/admin/config`**:
   - Reserved items cannot be deleted (`DELETE /api/admin/config/items/:id` rejects built-in items), and their `value_type`, `is_required`, `role_level`, and `writeonly` flags cannot be changed.
   - Items with `role_level = "admin"` can be viewed and edited by both `admin` and `superadmin` staff. Items with `role_level = "superadmin"` are hidden from `admin` callers and can only be viewed or modified by `superadmin`.
   - Items with `writeonly = true` (`MESSAGE_GATEWAY_ACCOUNT_TOKEN` and `DINGTALK_APP_SECRET`) are never returned in API responses (`value` is omitted/redacted on read).
   - Before committing any update, the backend validates the entire candidate `RuntimeSettings` snapshot across all interdependent fields, records a `config_item.updated` event in `clinic_journal_event`, updates the in-memory atomic snapshot, and notifies runtime listeners (`taggerRuntime` and `dingtalkRuntime`).

### Complete `runtime_settings.json` Template

Below is the complete 37-key structure matching [`runtime_settings.example.json`](runtime_settings.example.json):

```json
{
  "SYNC_POLL_INTERVAL": "10s",
  "STAFF_VERSION": "0",
  "TAGGER_AGENT_POOL_SIZE": "4",
  "INFRA_CHECK_INTERVAL": "20s",
  "RECORD_ACTION_WINDOW": "5m",
  "RECORD_PHOTO_MAX_COUNT": "9",
  "RECORD_PHOTO_MAX_SIZE_BYTES": "10485760",
  "SERVICE_DATE_REMINDER_ENABLED": "false",
  "SERVICE_DATE_REMINDER_LEAD_TIMES": "5h,3h",
  "SERVICE_DATE_REMINDER_TEMPLATE": "[电脑诊所]{{.Date}} {{.StartTime}} {{.Room}} 的值班还有{{.PendingCount}}个待审核工单，请及时处理。",
  "SERVICE_DATE_COMPLETION_REMINDER_DELAY": "30m",
  "SERVICE_DATE_COMPLETION_REMINDER_TEMPLATE": "[电脑诊所]{{.Date}} {{.StartTime}} {{.Room}} 的值班还有{{.PendingCount}}个待完成工单，请及时处理。",
  "MESSAGE_GATEWAY_URL": "http://127.0.0.1:8081",
  "MESSAGE_GATEWAY_ACCOUNT": "qq",
  "MESSAGE_GATEWAY_ACCOUNT_TOKEN": "",
  "MESSAGE_GATEWAY_TIMEOUT": "5s",
  "DINGTALK_NOTIFY_ENABLED": "false",
  "DINGTALK_BASE_URL": "",
  "DINGTALK_APP_CODE": "",
  "DINGTALK_APP_KEY": "",
  "DINGTALK_APP_SECRET": "",
  "DINGTALK_TIMEOUT": "10s",
  "DINGTALK_REMINDER_LEAD_TIME": "30m",
  "DINGTALK_REMINDER_POLL_INTERVAL": "1m",
  "DINGTALK_REDIRECT_ENABLED": "false",
  "DINGTALK_REDIRECT_RECEIVER": "",
  "DINGTALK_NOTIFICATION_TITLE": "电脑诊所工单状态更新",
  "DINGTALK_NOTIFICATION_HEADER": "网络开拓者协会",
  "DINGTALK_NOTIFICATION_QQ_ACCOUNT": "",
  "DINGTALK_TEMPLATE_CONFIRMED": "【{{.HEDR}}】您的预约已通过，请于{{.DATE}}前往{{.ROOM}}诊室。诊室地址为{{.LOCA}}。若因故无法按时前往，请在电脑义诊平台删除预约。\n感谢您对网协工作的理解！",
  "DINGTALK_TEMPLATE_REJECTED": "【{{.HEDR}}】您于{{.DATE}}的预约被驳回，驳回原因为：\n{{.REAS}}\n感谢您对网协工作的理解！",
  "DINGTALK_TEMPLATE_REFERRED": "【{{.HEDR}}】您于{{.DATE}}的预约建议联系售后进行维修，详细情况说明：\n{{.REAS}}\n感谢您对网协工作的理解！",
  "DINGTALK_TEMPLATE_TRANSFER": "【{{.HEDR}}】您于{{.DATE}}的预约被转送至{{.TRRO}}，请在预约时间前往{{.TRRO}}。诊室地址为{{.TRLO}}。\n感谢您对网协工作的理解！",
  "DINGTALK_TEMPLATE_NO_SHOW": "【{{.HEDR}}】由于您未在值班时间前往诊所，您于{{.DATE}}的预约已关闭。未到诊所会导致您后{{.BANDU}}无法预约。若您并未未到诊所，请联系{{.QQAC}}进行申诉。\n感谢您对网协工作的理解！",
  "DINGTALK_TEMPLATE_NO_SHOW_NO_BAN": "未到诊所（不启用黑名单）\n【{{.HEDR}}】由于您未在值班时间前往诊所，您于{{.DATE}}的预约已关闭。下次请务必按时前往诊所。\n感谢您对网协工作的理解！",
  "DINGTALK_TEMPLATE_REMINDER": "【{{.HEDR}}】您预约的位于{{.ROOM}}的值班即将开始，请在{{.DATE}}前往{{.ROOM}}诊室。诊所地址为{{.LOCA}}。",
  "LLM_MODEL_HEALTH_CHECK_INTERVAL": "1m"
}
```

### Group 1: `system` (System Configuration)

| Item Name | Type | Role | File / Built-in Default | Validation & Runtime Behavior |
| --- | --- | --- | --- | --- |
| `SYNC_POLL_INTERVAL` | `string` (duration) | `admin` | Required in `runtime_settings.json` (example: `10s`) | Non-negative Go duration (`>= 0s`). Returned by `GET /api/sync/config` and `GET /api/admin/sync/config` to tell browser clients how frequently to poll `GET /api/sync`. Setting `0s` tells clients to disable periodic polling. Takes effect on the next `/api/sync/config` request. |
| `STAFF_VERSION` | `int` | `admin` | Required in `runtime_settings.json` (example: `0`) | Non-negative integer (`>= 0`). Compared against the authenticated staff record's `version` column on every CAS session or Keycloak Bearer request. Incrementing `STAFF_VERSION` immediately invalidates all existing staff sessions until each staff member logs in again (which updates their staff row's `version`). |
| `TAGGER_AGENT_POOL_SIZE` | `int` | `superadmin` | Required in `runtime_settings.json` (example: `4`) | Positive integer (`>= 1`). Number of long-lived Eino chat model instances and prewarmed sessions maintained **per tag set** (`4` creates 4 record-tag sessions and 4 liquid-metal sessions). Increasing the pool size adds capacity immediately; decreasing it builds a new generation and waits for excess in-flight calls to finish before swapping. |
| `INFRA_CHECK_INTERVAL` | `string` (duration) | `admin` | Built-in default: `20s` | Go duration of at least `10s` (`>= 10s`). Controls how often the background infrastructure monitor probes PostgreSQL, SQLite, Redis, and the RustFS photo bucket. Takes effect after the current sleep cycle finishes. Not seeded from environment variables. |

### Group 2: `record` (Ticket & Photo Limits)

| Item Name | Type | Role | File / Built-in Default | Validation & Runtime Behavior |
| --- | --- | --- | --- | --- |
| `RECORD_ACTION_WINDOW` | `string` (duration) | `admin` | Required in `runtime_settings.json` (example: `5m`) | Positive Go duration (`> 0s`). TTL for the Redis undo snapshot stored when a staff member confirms, rejects, arrives, starts, completes, refers, or marks a ticket as no-show. Once this window expires, `POST /api/admin/records/:id/revert` is no longer allowed. Applies immediately to the next staff action. |
| `RECORD_PHOTO_MAX_COUNT` | `int` | `admin` | Required in `runtime_settings.json` (example: `9`) | Positive integer (`>= 1`). Maximum number of ordered photos (`position` `1..N`) that can be attached to a single ticket record. Applies immediately to the next photo upload request. |
| `RECORD_PHOTO_MAX_SIZE_BYTES` | `int` | `admin` | Required in `runtime_settings.json` (example: `10485760`) | Positive 64-bit integer (`>= 1`, default 10 MiB). Maximum allowed size in bytes for a single uploaded photo. Enforced when creating or replacing a record photo. Applies immediately to the next upload request. |

### Group 3: `reminder` (Admin Shift Reminders & `message-gateway`)

| Item Name | Type | Role | File / Built-in Default | Validation & Runtime Behavior |
| --- | --- | --- | --- | --- |
| `SERVICE_DATE_REMINDER_ENABLED` | `boolean` | `admin` | Required in `runtime_settings.json` (example: `false`) | `"true"` or `"false"`. Master switch for both pre-shift pending-ticket approval reminders and post-shift unfinished work-order completion reminders. Cannot be set to `"true"` unless both `MESSAGE_GATEWAY_URL` and `MESSAGE_GATEWAY_ACCOUNT_TOKEN` are non-empty. |
| `SERVICE_DATE_REMINDER_LEAD_TIMES` | `string` | `admin` | Required in `runtime_settings.json` (example: `5h,3h`) | Comma-separated list of at least one unique, positive Go duration in whole seconds (e.g., `5h,3h,30m`), sorted descending on save. Defines how long before a service date's `start_time` the backend checks for `pending` tickets and notifies scheduled admins. Removing a lead time automatically marks any unsent `pending` start-reminder rows for that lead time as `cancelled`. |
| `SERVICE_DATE_REMINDER_TEMPLATE` | `string` | `admin` | Built-in default: `[电脑诊所]{{.Date}} {{.StartTime}} {{.Room}} 的值班还有{{.PendingCount}}个待审核工单，请及时处理。` | Non-empty Go `text/template` validated with `missingkey=error`. Supported placeholders: `{{.Date}}` (`YYYY-MM-DD` in `CLINIC_TIMEZONE`), `{{.StartTime}}` (`HH:MM`), `{{.Room}}` (room name), `{{.PendingCount}}` (count of `pending` records), and `{{.LeadTime}}` (actual remaining time until shift start rounded down to the minute). |
| `SERVICE_DATE_COMPLETION_REMINDER_DELAY` | `string` (duration) | `admin` | Built-in default: `30m` | Positive Go duration in whole seconds (`> 0s`). How long after a service date's `end_time` the backend waits before checking whether any records remain unfinished (`pending`, `confirmed`, `arrived`, or `in_progress`) and sending a one-time completion reminder to scheduled admins. |
| `SERVICE_DATE_COMPLETION_REMINDER_TEMPLATE` | `string` | `admin` | Built-in default: `[电脑诊所]{{.Date}} {{.StartTime}} {{.Room}} 的值班还有{{.PendingCount}}个待完成工单，请及时处理。` | Non-empty Go `text/template` supporting the same 5 placeholders (`{{.Date}}`, `{{.StartTime}}`, `{{.Room}}`, `{{.PendingCount}}`, and `{{.LeadTime}}`, where `LeadTime` is the configured `SERVICE_DATE_COMPLETION_REMINDER_DELAY`). |
| `MESSAGE_GATEWAY_URL` | `string` | `superadmin` | Built-in default: `""` (example: `http://127.0.0.1:8081`) | Optional when reminders are disabled; required when `SERVICE_DATE_REMINDER_ENABLED=true`. Must be a valid `http://` or `https://` base URL with a host and no query string or fragment. Inside Docker Compose, use `http://message-gateway:8081`. |
| `MESSAGE_GATEWAY_ACCOUNT` | `string` | `superadmin` | Built-in default: `qq` | Non-empty URL path segment identifying the account in `message-gateway/accounts.json` (cannot be `.`, `..`, or contain `/`, `?`, or `#`). Requests are sent to `{MESSAGE_GATEWAY_URL}/api/v1/accounts/{MESSAGE_GATEWAY_ACCOUNT}/send_private_msg`. |
| `MESSAGE_GATEWAY_ACCOUNT_TOKEN` | `string` | `superadmin` | Built-in default: `""` (**write-only**) | Optional when reminders are disabled; required when `SERVICE_DATE_REMINDER_ENABLED=true`. Must match the selected account's `client_token` in `message-gateway/accounts.json`. Never returned by `/api/admin/config`. |
| `MESSAGE_GATEWAY_TIMEOUT` | `string` (duration) | `superadmin` | Built-in default: `5s` | Positive Go duration (`> 0s`). Per-request HTTP timeout when calling `message-gateway`. |

### Group 4: `dingtalk` (Customer DingTalk Message Center)

| Item Name | Type | Role | File / Built-in Default | Validation & Runtime Behavior |
| --- | --- | --- | --- | --- |
| `DINGTALK_NOTIFY_ENABLED` | `boolean` | `superadmin` | Built-in default: `false` | `"true"` or `"false"`. Enables customer ticket status notifications and pre-shift DingTalk reminder discovery/delivery. Enabling requires non-empty `DINGTALK_BASE_URL`, `DINGTALK_APP_CODE`, `DINGTALK_APP_KEY`, and `DINGTALK_APP_SECRET`. While `"false"`, immediate status notifications are skipped and pending pre-shift reminders pause in the database until re-enabled. |
| `DINGTALK_BASE_URL` | `string` | `superadmin` | Built-in default: `""` | Optional when disabled; required when `DINGTALK_NOTIFY_ENABLED=true`. Valid `http://` or `https://` URL without query or fragment (local fake: `http://127.0.0.1:9998`). |
| `DINGTALK_APP_CODE` | `string` | `superadmin` | Built-in default: `""` | Optional when disabled; required when `DINGTALK_NOTIFY_ENABLED=true`. Sent in the `msg-center-app-code` HTTP header. |
| `DINGTALK_APP_KEY` | `string` | `superadmin` | Built-in default: `""` | Optional when disabled; required when `DINGTALK_NOTIFY_ENABLED=true`. Open-platform `appKey` used to obtain access tokens. |
| `DINGTALK_APP_SECRET` | `string` | `superadmin` | Built-in default: `""` (**write-only**) | Optional when disabled; required when `DINGTALK_NOTIFY_ENABLED=true`. Open-platform `appSecret` used to obtain access tokens. Never returned by `/api/admin/config`. |
| `DINGTALK_TIMEOUT` | `string` (duration) | `superadmin` | Built-in default: `10s` | Positive Go duration (`> 0s`). Per-request HTTP timeout for token, send, and result queries. Worker delivery timeout per job is `3 * DINGTALK_TIMEOUT + 5s`. |
| `DINGTALK_REDIRECT_ENABLED` | `boolean` | `superadmin` | Built-in default: `false` | `"true"` or `"false"`. Development/testing override: when `"true"`, replaces the recipient of every outbound DingTalk message with `DINGTALK_REDIRECT_RECEIVER`. |
| `DINGTALK_REDIRECT_RECEIVER` | `string` | `superadmin` | Built-in default: `""` | Optional when redirect is disabled; required when `DINGTALK_REDIRECT_ENABLED=true`. Must contain a single DingTalk user ID (no commas `,` or `，`). |
| `DINGTALK_REMINDER_LEAD_TIME` | `string` (duration) | `admin` | Built-in default: `30m` | Positive Go duration (`> 0s`). How long before a service date's `start_time` a `confirmed` ticket becomes eligible for a pre-shift DingTalk arrival reminder. |
| `DINGTALK_REMINDER_POLL_INTERVAL` | `string` (duration) | `superadmin` | Built-in default: `1m` | Positive Go duration (`> 0s`). Polling interval for the DingTalk notification and reminder background worker. |
| `DINGTALK_NOTIFICATION_TITLE` | `string` | `admin` | Built-in default: `电脑诊所工单状态更新` | Non-empty string up to 128 runes. Used as the DingTalk message title for all customer notifications except room-transfer confirmation, which uses `工单转诊`. |
| `DINGTALK_NOTIFICATION_HEADER` | `string` | `admin` | Built-in default: `网络开拓者协会` | Non-empty organization name injected as `{{.HEDR}}` in all DingTalk templates. |
| `DINGTALK_NOTIFICATION_QQ_ACCOUNT` | `string` | `admin` | Built-in default: `""` | Optional appeal QQ number or contact string injected as `{{.QQAC}}` in DingTalk templates. |
| `DINGTALK_TEMPLATE_CONFIRMED` | `string` | `admin` | Built-in Chinese approval template | Sent when a ticket is confirmed without changing its room. Validated with Go `text/template` (`missingkey=error`); literal `\n` sequences are converted to newlines. |
| `DINGTALK_TEMPLATE_REJECTED` | `string` | `admin` | Built-in Chinese rejection template | Sent when a ticket is rejected (`{{.REAS}}` contains the rejection reason). |
| `DINGTALK_TEMPLATE_REFERRED` | `string` | `admin` | Built-in Chinese referral template | Sent when a ticket is referred to manufacturer/after-sales service (`{{.REAS}}` contains the referral reason). |
| `DINGTALK_TEMPLATE_TRANSFER` | `string` | `admin` | Built-in Chinese room-transfer template | Sent with title `工单转诊` when an admin confirms a ticket and selects a different clinic room (`{{.TRRO}}` and `{{.TRLO}}`). |
| `DINGTALK_TEMPLATE_NO_SHOW` | `string` | `admin` | Built-in Chinese ban-mode no-show template | Sent when a ticket becomes `no_show` and its room's campus has `no_show_ban_policy.enabled = true` (`{{.BANDU}}` renders the campus ban duration in hours, e.g. `48小时`). |
| `DINGTALK_TEMPLATE_NO_SHOW_NO_BAN` | `string` | `admin` | Built-in Chinese non-ban no-show template | Sent when a ticket becomes `no_show` and its room's campus has `no_show_ban_policy.enabled = false`. |
| `DINGTALK_TEMPLATE_REMINDER` | `string` | `admin` | Built-in Chinese arrival reminder template | Sent before the shift (`DINGTALK_REMINDER_LEAD_TIME`) for `confirmed` tickets. |

### Group 5: `llm` (LLM Model Pool Health Checks)

| Item Name | Type | Role | File / Built-in Default | Validation & Runtime Behavior |
| --- | --- | --- | --- | --- |
| `LLM_MODEL_HEALTH_CHECK_INTERVAL` | `string` (duration) | `superadmin` | Built-in default: `1m` | Go duration of at least `10s` (`>= 10s`). Interval between background connectivity probes for all models in `/api/admin/llm`. Takes effect after the current check interval completes. Not seeded from environment variables. |

---

## Backend Environment Variables

### Core, Database, and Timezone

| Variable | Code Default | `.env.example` / Compose Default | Description |
| --- | --- | --- | --- |
| `CLINIC_API_KEY` | — (**required**) | `local-dev-key` | Shared secret used by `ClientAuthMiddleware` to verify client request signatures (with a 5-minute timestamp window) on `/api/tickets`, `/api/service-dates`, `/api/campuses`, `/api/rooms`, `/api/announcements`, and legacy `/api/wechat`, `/api/date`, `/api/campus`, `/api/announcement` routes. Startup fails if empty. |
| `CLINIC_MONITOR_TOKEN` | `""` (disabled) | `""` | Dedicated read-only bearer token for `GET /internal/infrastructure`. Must be a non-empty ASCII token without whitespace matching `CLINIC_MONITOR_TOKEN` in `clinic-health-monitor`. When empty, `GET /internal/infrastructure` returns `404 Not Found`. Never reuse `CLINIC_API_KEY` or gateway tokens here. |
| `CLINIC_DB_DRIVER` | `sqlite` | `postgres` | Primary database driver: `"sqlite"` or `"postgres"`. Any other value stops startup. |
| `CLINIC_DB_DSN` | `clinic.db` | Dev Compose: `postgres://clinic:clinic@db:5432/clinic?sslmode=disable`; Prod Compose: `postgres://clinic:clinic@host.containers.internal:5432/clinic?sslmode=disable` | Database connection string (file path/URI for `sqlite`, PostgreSQL connection URL or DSN for `postgres`). |
| `DB_SLOW_QUERY` | `500ms` | `500ms` | Positive Go duration threshold above which GORM logs slow SQL queries at `WARN` level. |
| `CLINIC_DB_BACKUP_PATH` | `""` (disabled) | `data/clinic-backup.db` | Local SQLite file path for PostgreSQL-to-SQLite replication and failover. Requires `CLINIC_DB_DRIVER=postgres` (setting it with `sqlite` stops startup). Leave empty to run PostgreSQL without local SQLite failover. |
| `CLINIC_DB_SYNC_INTERVAL` | `30s` | `30s` | Positive Go duration between background journal replay passes and PostgreSQL recovery checks when failover is enabled. |
| `CLINIC_DB_OPERATION_TIMEOUT` | `10s` | `10s` | Positive Go duration bounding each managed SQL transaction or replay pass, including waiting for the replication coordinator lock. PostgreSQL initial connection timeout is capped at `min(CLINIC_DB_OPERATION_TIMEOUT, 5s)`. |
| `CLINIC_DB_STARTUP_TIMEOUT` | `2m` | `2m` | Positive Go duration deadline for startup journal recovery, GORM schema migrations, and the initial PostgreSQL-to-SQLite snapshot. |
| `CLINIC_TIMEZONE` | Fixed `UTC+8` zone | `Asia/Shanghai` | Timezone used for service-date day boundaries, reminder date/time formatting, and nightly midnight ticket cleanup. **Important:** When `CLINIC_TIMEZONE` is unset, the backend uses a built-in fixed `UTC+8` zone; when `CLINIC_TIMEZONE` is set in the environment, it is parsed with Go's `time.LoadLocation` and **must** be a valid IANA timezone identifier such as `Asia/Shanghai` or `UTC` (setting literal `"UTC+8"` in `.env` will fail `time.LoadLocation`). |
| `TZ` | Unset | Prod Compose: `Asia/Shanghai` | Container OS timezone used by standard C/Go local-time formatting (`alpine` includes `tzdata`). Application business dates always use `CLINIC_TIMEZONE`. |

### PostgreSQL Failover to SQLite

Setting `CLINIC_DB_BACKUP_PATH` (with `CLINIC_DB_DRIVER=postgres`) activates the replication coordinator (`internal/database/replica`):

- **Filesystem & Locking Requirements**: The backend resolves `CLINIC_DB_BACKUP_PATH` to an absolute path, creates its parent directory with `0700` permissions, and creates `<path>` plus `<path>.lock` with `0600` permissions. It holds an exclusive SQLite transaction (`BEGIN EXCLUSIVE` with `_busy_timeout=0`) on `<path>.lock` for the lifetime of the process so a second backend process pointing at the same backup path is immediately rejected. In Docker/Podman, mount the parent directory (`/app/data`) as a persistent volume (`backenddata`); container writable layers are lost on container recreation. Keep `<path>`, `<path>-wal`, `<path>-shm`, and `<path>.lock` together and never copy, edit, or delete them while the backend is running.
- **Startup Behavior**:
  - Startup logs explicitly print either `database: SQLite failover enabled; active=<postgres|sqlite> backup=<path> sync_interval=<interval>` or `database: PostgreSQL only; SQLite failover disabled because CLINIC_DB_BACKUP_PATH is empty`.
  - On the **first initialization** of a backup file (or after a replication schema signature bump), PostgreSQL **must** be reachable so the backend can run migrations and take a full snapshot of all managed tables (`clinic_*` and `auth_session`).
  - On **subsequent startups**, pending journal batches are replayed before schema migrations run. If PostgreSQL is unreachable during startup, the backend verifies `PRAGMA quick_check`, validates the stored binary schema signature (`databaseSignature()`), and starts in `sqlite` fallback mode using the last completed snapshot plus all pending journal batches. Do **not** deploy a binary that changes database models or migrations while PostgreSQL is down, as the schema signature mismatch will intentionally stop startup to prevent data corruption.
- **Write Durability and Failover Mechanics**:
  - Only **one backend writer instance** is supported. All SQL transactions are serialized to preserve replay order; direct manual SQL edits or running `cmd/benchseed` against PostgreSQL bypass the replication journal.
  - During normal operation (`active=postgres`), every mutation is captured as concrete row changes with explicit primary keys and flushed to the SQLite journal (`_journal_mode=WAL`, `_synchronous=FULL`) *before* PostgreSQL commits.
  - If a PostgreSQL connection failure occurs (ordinary SQL constraint or validation errors do not trigger failover), the coordinator catches SQLite up with any unapplied journal batches and switches traffic to `sqlite`. While on `sqlite`, application changes and their pending journal batches commit atomically in SQLite.
  - When PostgreSQL becomes reachable again, the background worker replays pending batches to PostgreSQL using idempotent replay IDs, drains the tail under the coordinator lock, switches active traffic back to `postgres`, reloads `ConfigService` runtime settings from the database, and bumps all 11 Redis sync counters.
  - Note: If a process crashes after preparing a durable journal batch but before PostgreSQL acknowledges the commit, recovery will complete that transaction even if the original HTTP caller saw an error. External side effects (HTTP responses, S3 uploads, outbound messages) are not replayed by the database journal.

### Redis

Redis is a mandatory startup dependency used for the 11 data sync counters (`clinic:sync:<group>`) and the revertible staff action store (`RECORD_ACTION_WINDOW`).

| Variable | Code Default | `.env.example` / Compose Default | Description |
| --- | --- | --- | --- |
| `REDIS_ADDR` | — (**required**) | `redis:6379` (`127.0.0.1:6379` in `dev.sh`) | `host:port` of the Redis server. Verified at startup with a 5-second `PING` timeout; the backend exits if `REDIS_ADDR` is empty or unreachable. |
| `REDIS_PASSWORD` | `""` | `""` | Redis authentication password. In `docker-compose.prod.yml`, setting `REDIS_PASSWORD` also configures the bundled Redis container with `--requirepass`. |
| `REDIS_DB` | `0` | `0` | Numeric Redis database index (`>= 0`). |

### Sessions, CAS, and Keycloak Authentication

Staff and admins authenticate either via browser session cookies issued by CAS (`/login` -> `/serviceValidate`) or via `Authorization: Bearer <jwt>` tokens issued by Keycloak. Mutating session-authenticated requests (`/api/admin/*`) also require a matching CSRF token header (`X-CSRF-Token`) paired with the CSRF cookie.

| Variable | Code Default | `.env.example` / Compose Default | Description |
| --- | --- | --- | --- |
| `SESSION_COOKIE_NAME` | `sessionid` | `sessionid` | Name of the HTTP-only session cookie storing the opaque session token. |
| `CSRF_COOKIE_NAME` | `csrf_token` | `csrf_token` | Name of the readable cookie storing the CSRF token. |
| `SESSION_COOKIE_SECURE` | `false` | `false` | Whether to set the `Secure` attribute on session and CSRF cookies (set `true` behind HTTPS in production). |
| `SESSION_COOKIE_SAMESITE` | `lax` | `lax` | Cookie `SameSite` policy: `"none"`, `"lax"`, or `"strict"` (case-insensitive). Any other value stops startup. |
| `SESSION_TTL` | `336h` (14 days) | `336h` | Positive Go duration for server-side session expiration in `auth_session` and cookie `Max-Age`. |
| `CAS_SERVER_URL` | `""` | `""` (`http://127.0.0.1:9999` in `dev.sh`) | Base URL of the CAS server. When empty, `GET /login` returns `503 Service Unavailable`. |
| `APP_BASE_URL` | `""` | `http://localhost:5173` (`http://127.0.0.1:5173` in `dev.sh`) | Public base URL of the admin frontend used to construct the CAS `service` callback URL (`{APP_BASE_URL}/login?next=...`) and logout return URL. **Required whenever `CAS_SERVER_URL` is set**; startup fails if `CAS_SERVER_URL` is non-empty and `APP_BASE_URL` is empty. |
| `CAS_DEFAULT_REDIRECT` | `/manage/` | `/` | Default frontend path to redirect to after `/login` when the caller did not supply a valid relative `next` query parameter. |
| `CAS_HTTP_TIMEOUT` | `10s` | `10s` | Positive Go duration timeout for outbound CAS ticket-validation requests (`/serviceValidate`). |
| `CAS_LOGOUT_RETURN_PARAM` | `""` | Unset | Optional query parameter name appended to the CAS `/logout` URL carrying `APP_BASE_URL` as the post-logout return address. |
| `KEYCLOAK_REALM_URL` | `""` | `""` | Keycloak realm issuer URL. When **both** `KEYCLOAK_REALM_URL` and `KEYCLOAK_CLIENT_ID` are non-empty, `AdminAuthMiddleware` accepts Keycloak Bearer JWTs in addition to session cookies. |
| `KEYCLOAK_CLIENT_ID` | `""` | `""` | Expected audience / client ID for Keycloak Bearer JWT verification. |

### Object Storage (S3) and Multimeter Downloads

Storage configuration is validated at startup, and the backend executes `HeadBucket` against the photo bucket (`S3_BUCKET`) with a 10-second timeout before starting workers or serving HTTP traffic.

| Variable | Code Default | `.env.example` / Compose Default | Description |
| --- | --- | --- | --- |
| `S3_ENDPOINT` | — (**required**) | `http://localhost:9000` (prod: `https://s3.bitnp.net`) | Browser-facing S3 endpoint URL used to generate presigned `PUT` and `GET` URLs for photo uploads/downloads and multimeter binary downloads. |
| `S3_INTERNAL_ENDPOINT` | `""` (uses `S3_ENDPOINT`) | Compose: `http://rustfs:9000` (`.env.example`: `""`) | Optional backend-only S3 endpoint used for direct server-to-storage calls (`HeadBucket`, `HeadObject`, `PutObject`, `GetObject`, `DeleteObject`). Leave empty in `.env`: Docker Compose automatically injects `http://rustfs:9000` for containers while host processes use `S3_ENDPOINT`. Never hardcode `http://127.0.0.1:9000` in `.env` if the backend runs inside a container. |
| `S3_BUCKET` | — (**required**) | `clinic-photos-dev` (prod: `clinic-photos`) | Private S3 bucket storing ticket photos under `temporary/` and `photos/`. Application credentials must allow `s3:ListBucket` (for startup `HeadBucket`) and object read/write/delete on the bucket. |
| `S3_REGION` | — (**required**) | `us-east-1` | AWS/S3 signing region (typically `us-east-1` for RustFS). |
| `S3_ACCESS_KEY_ID` | — (**required**) | — | Dedicated application access key ID for the photo bucket. Never use the RustFS root credentials here. |
| `S3_SECRET_ACCESS_KEY` | — (**required**) | — | Dedicated application secret access key for the photo bucket. |
| `S3_PUT_URL_TTL` | `5m` | `5m` | Positive Go duration for presigned photo upload (`PutObject`) URL expiration. |
| `S3_GET_URL_TTL` | `10m` | `10m` | Positive Go duration for presigned photo download (`GetObject`) and multimeter executable download URL expiration. |
| `MULTIMETER_S3_BUCKET` | `clinic-executable` | `clinic-executable` | Private S3 bucket storing stress-test helper binaries under `multimeter/latest/` (`GET /api/downloads/stress-test-helper/download`) and `dxcompiler/dxcompiler.dll` (`GET /api/downloads/stress-test-helper/dxcompiler`). |
| `MULTIMETER_S3_ACCESS_KEY_ID` | Falls back to `S3_ACCESS_KEY_ID` | `""` | Optional dedicated read-only access key ID for `MULTIMETER_S3_BUCKET`. When empty, the backend reuses `S3_ACCESS_KEY_ID` and `rustfs-init` attaches the read-only `clinic-multimeter-reader` policy to the photo application user. |
| `MULTIMETER_S3_SECRET_ACCESS_KEY` | Falls back to `S3_SECRET_ACCESS_KEY` | `""` | Optional dedicated read-only secret key for `MULTIMETER_S3_BUCKET`. When empty, falls back to `S3_SECRET_ACCESS_KEY`. |

### Bundled RustFS Provisioning

Both `docker-compose.yml` and `docker-compose.prod.yml` bundle a private `rustfs` service and a one-shot `rustfs-init` provisioner (`deploy/rustfs/init.sh`) that creates `S3_BUCKET`, the `temporary/` and `photos/` prefixes, `MULTIMETER_S3_BUCKET`, bucket-scoped IAM policies, and the dedicated application user(s).

| Variable | Default | Description |
| --- | --- | --- |
| `RUSTFS_IMAGE_TAG` | `latest` | Docker image tag for `rustfs/rustfs`. |
| `RUSTFS_CLI_IMAGE_TAG` | `v0.1.36` | Docker image tag for the `rustfs/rc` provisioning CLI container. |
| `RUSTFS_ACCESS_KEY` | — (**required for Compose**) | RustFS root access key used exclusively by `rustfs` and `rustfs-init` for provisioning and break-glass administration. Must not contain `/`. Never passed to `backend`. |
| `RUSTFS_SECRET_KEY` | — (**required for Compose**) | RustFS root secret key used exclusively by `rustfs` and `rustfs-init`. |
| `RUSTFS_LOG_LEVEL` | `info` | Log level passed to `RUSTFS_OBS_LOGGER_LEVEL`. |
| `S3_API_PORT` | `9000` | Host port mapped to container `:9000` for the S3 API. |
| `RUSTFS_S3_BIND_ADDRESS` | `127.0.0.1` | Host bind address for `S3_API_PORT` (loopback-only by default). |
| `RUSTFS_CONSOLE_PORT` | `9001` | Host port mapped to container `:9001` for the RustFS web console. |
| `RUSTFS_CONSOLE_BIND_ADDRESS` | `127.0.0.1` | Host bind address for `RUSTFS_CONSOLE_PORT` (reach remotely via `ssh -L 9001:127.0.0.1:9001 server`). |
| `S3_CORS_ALLOWED_ORIGINS` | `""` (`.env.example`: `http://localhost:5173,http://localhost:5174`) | Comma-separated list of frontend origins allowed to perform browser XHR/fetch uploads and downloads using presigned URLs. Set your production HTTPS origins (never use `*`). |

Generate non-root and root credentials without `/` characters using:

```bash
openssl rand -hex 16 | tr '[:lower:]' '[:upper:]'   # Access key (32 uppercase hex chars)
openssl rand -hex 24                                 # Secret key (48 lowercase hex chars)
```

### Legacy In-Process Messaging (`NAPCAT_*` / `MESSAGE_*`)

`internal/app/message_config.go` still parses legacy environment variables (`NAPCAT_BASE_URL`, `NAPCAT_ACCESS_TOKEN`, `NAPCAT_SENDER_KEY`, `NAPCAT_TIMEOUT`, `NAPCAT_DIRECTORY_REFRESH`, `NAPCAT_DIRECTORY_RETRY`, `NAPCAT_DIRECTORY_TIMEOUT`, `NAPCAT_GROUP_TEMP_SESSION`, `MESSAGE_QUEUE_SIZE`, `MESSAGE_SEND_TIMEOUT`, `MESSAGE_MAX_ATTEMPTS`, `MESSAGE_RETRY_BACKOFF`, `MESSAGE_GAP_MODE`, `MESSAGE_GAP_MIN`, `MESSAGE_GAP_FIXED`, `MESSAGE_GAP_LENGTH_BASE`, `MESSAGE_GAP_PER_RUNE`, `MESSAGE_GAP_JITTER`) for the frozen `internal/message` package.

**Do not set `NAPCAT_BASE_URL` in any development or production environment.** When `NAPCAT_BASE_URL` is empty (the default), the legacy in-process NapCat client and message queue remain disabled, and all QQ messaging is handled by `message-gateway`.

---

## Subsystem Deep Dives

### LLM Model Pool and Tagger Agent

The ticket tagger runs in-process using Eino OpenAI-compatible chat models (`internal/agent` and `internal/llm`):

- **Per-Model Configuration (`/api/admin/llm`)**: Superadmins manage models via `GET /api/admin/llm/pool`, `POST /api/admin/llm/models`, `PUT /api/admin/llm/models/:id`, `DELETE /api/admin/llm/models/:id`, and `PUT /api/admin/llm/policies/tagger`. Each model stores its `name`, `base_url`, write-only `api_key`, provider `model` identifier, `context_window` (tokens), `timeout_seconds` (bounds both a single provider call and waiting for an idle session in the pool), and optional `reasoning_effort`. Ordinary models use deterministic sampling (`temperature = 0`), while models with a non-empty `reasoning_effort` use provider defaults.
- **Session Pools and Context Reset**: For the active model selected by the `tagger` consumer policy, the backend creates two independent pools of `TAGGER_AGENT_POOL_SIZE` sessions: one preloaded with the **record problem-tag catalog** system prompt and one preloaded with the **liquid-metal risk catalog** system prompt. Because the system prompt stays at the beginning of each session, providers supporting prefix caching can reuse it across tickets. When a session's cumulative token usage reaches `context_window`, the session automatically resets back to the system prompt.
- **Health Checks and Failover**: Every `LLM_MODEL_HEALTH_CHECK_INTERVAL` (`1m`), the backend sends a minimal probe completion to every configured model, updates `last_checked_at` in the database (cleared whenever a model is edited), updates the in-memory health verdict (`unknown` on startup, then `up` or `down`), and increments the `model` sync counter (`clinic:sync:model`).
  - The switcher always prefers the first model in the `tagger` policy whose verdict is not `down`.
  - **Planned switches** (editing models, changing the `tagger` policy, changing `TAGGER_AGENT_POOL_SIZE`, or recovering back to a higher-priority model) build the candidate session pools first and wait for in-flight tagging jobs to finish (up to 1 minute on recovery) before swapping generations, so no running job is aborted and a failed candidate build leaves the existing generation active.
  - **Unplanned failover** (when the currently active model fails a health check) switches immediately to the next healthy model in the `tagger` policy.
- **One-Time Legacy Migration**: On startup, if the LLM model pool is empty and the database still contains complete legacy `TAGGER_LLM_API_KEY`, `TAGGER_LLM_BASE_URL`, and `TAGGER_LLM_MODEL` items (plus optional `TAGGER_CONTEXT_TOKENS` and `TAGGER_TIMEOUT`), `migrateLegacyTaggerSettings` automatically creates a model and assigns it to the `tagger` policy, then deletes the legacy `TAGGER_LLM_*` items from `clinic_config_item`.

### Outbound QQ Messaging (`message-gateway`)

Service-date shift reminders for admins are sent via the external `message-gateway` service over HTTP:

- **Account-Scoped Authentication**: There is no global gateway API key. `message-gateway` defines accounts in `message-gateway/accounts.json`, where each account has:
  - `access_token`: The private OneBot token used between `message-gateway` and NapCat (never shared with backend callers).
  - `client_token`: The bearer token used by callers (`clinic-backend` and `clinic-health-monitor`) when calling the gateway.
- **Reminder Eligibility and Scheduling**:
  - Only `admin` and `superadmin` staff with a non-empty QQ number who are assigned to an **enabled** work schedule matching the service date's date range, weekday, and room receive reminders.
  - Service start/end timestamps are stored in the database as UTC instants and formatted in `CLINIC_TIMEZONE`.
  - Pre-shift approval reminders (`SERVICE_DATE_REMINDER_LEAD_TIMES`, default `5h,3h`) count only `pending` tickets and stop retrying once the service window starts.
  - Post-shift completion reminders (`SERVICE_DATE_COMPLETION_REMINDER_DELAY`, default `30m` after `end_time`) count `pending`, `confirmed`, `arrived`, and `in_progress` records (`completed`, `rejected`, `referred`, and `no_show` are excluded) and are sent once per service date and assigned admin.
  - Failed gateway submissions are retried with backoff up to 8 attempts. A job is marked `sent` once `message-gateway` accepts it into its in-memory queue.

### DingTalk V2 Message Center and Template Placeholders

Customer ticket notifications and pre-shift arrival reminders use `internal/notification/client/dingtalk.go` against the V2 DingTalk message-center API:

1. **Token Lifecycle (`GET /prod-api/auth/open/platform/getToken`)**: Sends `{"appKey": ..., "appSecret": ...}`, caches the returned `access_token`, and proactively refreshes it on the first operation at or after 80% of `expires_in` (which the V2 API reports in **minutes**).
2. **Message Submission (`POST /prod-api/msg-center/api/send/msg`)**: Authenticates with `open-access-token` and `msg-center-app-code` headers and submits the rendered text message to the customer's DingTalk ID (`record.user`, or `DINGTALK_REDIRECT_RECEIVER` when `DINGTALK_REDIRECT_ENABLED=true`).
3. **Delivery Verification (`GET /prod-api/msg-center/api/get/result?msgId=...`)**: Polls the same message ID for up to 5 seconds while the `dingTalk` detail is pending, including `send_mq` (queued) and `consume` (picked up by the queue consumer without a reported error or failure). Delivery requires `send_success` with `sendSuccessCount >= 1`, `sendFailedCount == 0`, and `unauthorizedCount == 0`.
4. **Persistence and Retries**: Status notifications are persisted in `clinic_record_dingtalk_notification` and pre-shift reminders in `clinic_record_dingtalk_reminder`. Both survive restarts and retry transient delivery failures with backoff without rolling back the underlying ticket state transition.

#### Supported DingTalk Template Placeholders

All seven `DINGTALK_TEMPLATE_*` settings are validated at save time against this exact placeholder map (`missingkey=error`):

| Placeholder | Value Injected at Render Time |
| --- | --- |
| `{{.HEDR}}` | Organization header from `DINGTALK_NOTIFICATION_HEADER` (default `网络开拓者协会`). |
| `{{.DATE}}` | Appointment date and service window in `CLINIC_TIMEZONE`, formatted as `YYYY-MM-DD的HH:MM-HH:MM`. |
| `{{.ID}}` | Ticket record ID prefixed with `#` (for example `#42`). |
| `{{.ROOM}}` | Originally booked clinic room name. |
| `{{.LOCA}}` | Originally booked clinic room address. |
| `{{.TRRO}}` | Target room name when an admin confirms a ticket and transfers it to a different room (`调整场地`). |
| `{{.TRLO}}` | Target room address when a ticket is transferred on confirmation. |
| `{{.REAS}}` | Rejection reason (`rejected`) or referral reason (`referred`). |
| `{{.QQAC}}` | Appeal QQ account from `DINGTALK_NOTIFICATION_QQ_ACCOUNT`. |
| `{{.BANDU}}` | Active no-show ban duration from the booked room's campus policy (`no_show_ban_policy`), formatted in numeric hours such as `48小时` or `36小时`. Used by `DINGTALK_TEMPLATE_NO_SHOW`. |

### Infrastructure Probes and `clinic-health-monitor`

`clinic-backend` exposes three health/infrastructure endpoints:

1. **`GET /healthz` (Public Liveness/Readiness)**:
   - Always pings Redis.
   - When `CLINIC_DB_BACKUP_PATH` is set, also checks managed database readiness and returns `{"status": "ok", "database": {"active": "postgres"|"sqlite", "pending_batches": N}}` (or `503` if Redis or the active database is down).
   - When `CLINIC_DB_BACKUP_PATH` is empty, returns `{"status": "ok"}` as long as Redis responds.
2. **`GET /api/admin/infrastructure` (Admin Session Auth)** and **`GET /internal/infrastructure` (`Authorization: Bearer <CLINIC_MONITOR_TOKEN>`)**:
   - Serve the latest cached snapshot from the background `infraMonitor` (`internal/app/infra_monitor.go` and `infrastructure.go`), which runs once at startup and then every `INFRA_CHECK_INTERVAL` (`20s`) under a 2-second per-round deadline.
   - Reading either endpoint **never** triggers a live database/storage probe or failover.
   - Response shape:
     ```json
     {
       "postgres": { "status": "up", "in_use": true },
       "sqlite": { "status": "up", "in_use": false },
       "redis": { "status": "up", "in_use": true },
       "rustfs": { "status": "up", "in_use": true },
       "database_ready": true,
       "checked_at": "2026-12-01T12:00:00Z"
     }
     ```
   - Each component's `status` is `"up"`, `"down"`, or `"not_configured"`.

#### `clinic-health-monitor` Environment Variables (`docker-compose.prod.yml`)

| Variable | Compose Default | Description |
| --- | --- | --- |
| `HEALTH_MONITOR_IMAGE_TAG` | `latest` | Docker image tag for `ghcr.io/bitnp/clinic-health-monitor`. |
| `MAINTAINER_QQ_IDS` | — (**required in prod Compose**) | Comma-separated QQ user IDs that receive private outage and recovery alerts. |
| `MONITOR_MESSAGE_GATEWAY_URL` | `http://message-gateway:8081/api/v1/accounts/qq` | Account-scoped OneBot base URL passed to the monitor container as `MESSAGE_GATEWAY_URL`. |
| `MESSAGE_GATEWAY_ACCOUNT_TOKEN` | — (**required in prod Compose**) | The gateway account's `client_token` from `message-gateway/accounts.json`. Also seeds the backend's `MESSAGE_GATEWAY_ACCOUNT_TOKEN` item on first startup. |
| `MONITOR_TARGET_URL` | `http://backend:8080/healthz` | Primary backend health URL polled by the monitor. |
| `MONITOR_TARGET_NAME` | `clinic-backend` | Target label included in backend alert messages. |
| `MONITOR_INFRASTRUCTURE_URL` | `""` (disabled) | Optional infrastructure probe URL (`http://backend:8080/internal/infrastructure` in Compose, or `http://systemd-clinic30:8080/internal/infrastructure` in Podman quadlets). Must be paired with `CLINIC_MONITOR_TOKEN` in both the backend and monitor environments. Alerts when database redundancy is degraded (e.g. SQLite fallback) or when the active database, Redis, or RustFS is down. |
| `MONITOR_FRONTEND_URL` | `http://admin-frontend:80/` | Optional admin frontend URL polled by the monitor (empty disables frontend polling). |
| `MONITOR_FRONTEND_NAME` | `clinic-admin-frontend` | Target label included in frontend alert messages. |
| `MONITOR_INSTANCE_NAME` | `clinic-prod` | Environment/instance label included in alert messages. |
| `MONITOR_INTERVAL` | `30s` | Polling interval between health checks. |
| `MONITOR_TIMEOUT` | `5s` | Per-request HTTP timeout for health checks. |
| `MONITOR_FAILURE_THRESHOLD` | `3` | Consecutive failed checks required before sending an outage alert. |
| `MONITOR_RECOVERY_THRESHOLD` | `1` | Consecutive successful checks required before marking a target recovered. |
| `MONITOR_ALERT_REPEAT_INTERVAL` | `0s` | Repeat alert interval during a prolonged outage (`0s` sends only one alert per outage). |
| `MONITOR_NOTIFY_RECOVERY` | `true` | Whether to send a recovery notification when a target returns to healthy. |

---

## Docker Compose, Frontend Proxy, and Local Development

### Development Compose Stack (`docker-compose.yml`)

`docker-compose.yml` runs PostgreSQL 18 (`db` using volume `pgdata18`), Redis 7 (`redis` using volume `redisdata`), RustFS (`rustfs` using volume `rustfsdata`), `rustfs-init`, and `backend` (listening on host `:8080` and persisting `/app/data` in volume `backenddata`).

| Variable | Default | Description |
| --- | --- | --- |
| `POSTGRES_USER` | `clinic` | Bundled PostgreSQL 18 superuser/application user. |
| `POSTGRES_PASSWORD` | `clinic` | Bundled PostgreSQL 18 password. |
| `POSTGRES_DB` | `clinic` | Bundled PostgreSQL 18 database name. |
| `POSTGRES_PORT` | `5432` | Host port mapped to container `:5432`. |
| `MESSAGE_GATEWAY_NETWORK` | `message-gateway` | Name of the external Docker network shared with `../message-gateway`. |

### Production Compose Stack (`docker-compose.prod.yml`)

`docker-compose.prod.yml` runs `redis`, `rustfs`, `rustfs-init`, `backend`, `health-monitor`, and `admin-frontend` with `pull_policy: never`, connecting to the host's PostgreSQL instance at `host.containers.internal:5432`.

| Variable | Default | Description |
| --- | --- | --- |
| `BACKEND_IMAGE_TAG` | `latest` | Image tag for `ghcr.io/bitnp/clinic-backend`. |
| `ADMIN_FRONTEND_IMAGE_TAG` | `latest` | Image tag for `ghcr.io/bitnp/clinic_admin_frontend`. |
| `HEALTH_MONITOR_IMAGE_TAG` | `latest` | Image tag for `ghcr.io/bitnp/clinic-health-monitor`. |
| `ADMIN_FRONTEND_PORT` | `5173` | Host port exposed by the `admin-frontend` Caddy container. |
| `BACKEND_UPSTREAM` | `http://backend:8080` | Upstream backend URL to which the `admin-frontend` Caddy server proxies `/api`, `/login`, and `/logout`. |
| `POSTGRES_USER` / `POSTGRES_PASSWORD` / `POSTGRES_DB` | `clinic` | Used to construct the default `CLINIC_DB_DSN` (`postgres://clinic:clinic@host.containers.internal:5432/clinic?sslmode=disable`) when `CLINIC_DB_DSN` is not explicitly set in `.env`. |

### Admin Frontend Reverse Proxy

`clinic_admin_frontend` serves the Vue SPA via Caddy on `:5173` and reverse-proxies `/api/*`, `/login`, and `/logout` to `BACKEND_UPSTREAM` (`http://backend:8080` in `docker-compose.prod.yml`, or `http://host.docker.internal:8080` in standalone frontend dev). Because browser requests to `/api`, `/login`, and `/logout` stay same-origin with the frontend on `:5173`, the backend does not require CORS headers for API calls; only RustFS requires `S3_CORS_ALLOWED_ORIGINS` for direct browser-to-S3 presigned uploads and downloads.

### Local Development

`scripts/dev.sh` loads `.env` (if present), ensures `runtime_settings.json` exists, writes helper logs to `${LOG_DIR:-${TMPDIR:-/tmp}/clinic-dev}` (`postgres.log`, `fake_cas.log`, `redis.log`, `rustfs.log`, `message-gateway.log`, `fake-napcat.log`), and applies the following defaults when variables are not already set in `.env`:

| Variable | `scripts/dev.sh` Default | Purpose |
| --- | --- | --- |
| `CAS_PORT` | `9999` | Port for `fake/fake_cas.go`. |
| `CAS_ROLE` | `admin` | Fake CAS identity role (`staff`, `admin`, or `superadmin`, overridden by `--role`). |
| `POSTGRES_PORT` | `5432` | Host port for bundled PostgreSQL (`docker compose up -d db`). |
| `POSTGRES_USER` / `POSTGRES_PASSWORD` / `POSTGRES_DB` | `clinic` | Credentials used for `pg_isready` and the default `CLINIC_DB_DSN`. |
| `DINGTALK_PORT` | `9998` | Port for `fake/fake_dingtalk.go` (`FAKE_DINGTALK_ADDR=127.0.0.1:9998`). |
| `REDIS_PORT` | `6379` | Host port for Redis (`clinic-dev-redis` container or local `redis-server`). |
| `REDIS_CONTAINER` | `clinic-dev-redis` | Container name when starting Redis via Docker. |
| `BACKEND_PORT` | `8080` | Port checked before launching `go run .`. |
| `MESSAGE_GATEWAY_DIR` | `../message-gateway` | Path to the sibling `message-gateway` repository. |
| `MESSAGE_GATEWAY_URL` | `http://127.0.0.1:8081` | Exported for initial runtime-setting seeding. |
| `CLINIC_DB_DRIVER` | `postgres` | Uses PostgreSQL unless `.env` sets `CLINIC_DB_DRIVER=sqlite`. |
| `CLINIC_DB_DSN` | `postgres://clinic:clinic@127.0.0.1:5432/clinic?sslmode=disable` | Local PostgreSQL connection string. |
| `CLINIC_API_KEY` | `local-dev-key` | Shared secret for client API signatures. |
| `REDIS_ADDR` | `127.0.0.1:6379` | Local Redis address. |
| `REDIS_PASSWORD` / `REDIS_DB` | `""` / `0` | Local Redis credentials and DB index. |
| `CAS_SERVER_URL` | `http://127.0.0.1:9999` | Points backend CAS client at `fake_cas.go`. |
| `DINGTALK_BASE_URL` | `http://127.0.0.1:9998` | Points initial DingTalk seed at `fake_dingtalk.go`. |
| `DINGTALK_APP_CODE` / `DINGTALK_APP_KEY` / `DINGTALK_APP_SECRET` | `local-dev-app` / `local-dev-key` / `local-dev-secret` | Credentials accepted by `fake_dingtalk.go`. |
| `APP_BASE_URL` | `http://127.0.0.1:5173` | Redirect target for CAS login/logout. |
| `CAS_DEFAULT_REDIRECT` | `/` | Post-login fallback path. |
| `SESSION_COOKIE_SAMESITE` | `lax` | Cookie `SameSite` mode for local HTTP development. |
| `NAPCAT_BASE_URL` | `""` (explicitly cleared) | Forces the legacy in-process NapCat manager off. |

#### Fake CAS Identities (`--role`)

| `--role` Value | Account ID | Display Name | QQ Number | CAS Groups / Realms |
| --- | --- | --- | --- | --- |
| `staff` | `manual-staff` | `Manual Staff` | `123456781` | Group: `/clinic` |
| `admin` (default) | `manual-admin` | `Manual Admin` | `123456782` | Groups: `/clinic`, `/management` |
| `superadmin` | `manual-superadmin` | `Manual Superadmin` | `123456783` | Realm: `clinic-maintainer`, Group: `/clinic` |

To switch roles during local development, restart `scripts/dev.sh --role <role>`, then log out and log back in through the frontend so CAS issues a new session for the selected account.

#### Manual Step-by-Step Startup (Without `scripts/dev.sh`)

If you prefer to start each dependency manually in separate terminals:

```bash
# 1. Prepare configuration files
cp .env.example .env
cp runtime_settings.example.json runtime_settings.json
# Edit .env to set S3_ACCESS_KEY_ID, S3_SECRET_ACCESS_KEY, RUSTFS_ACCESS_KEY, RUSTFS_SECRET_KEY

# 2. Start PostgreSQL, Redis, and RustFS (+ bucket provisioning)
docker compose up -d db redis rustfs
docker compose run --rm rustfs-init

# 3. Start fake CAS (:9999) and fake DingTalk (:9998)
go run fake/fake_cas.go --role admin --addr 127.0.0.1:9999
go run fake/fake_dingtalk.go

# 4. Start message-gateway (:8081) and fake-napcat (:3001)
(cd ../message-gateway && set -a && source .env && set +a && \
  HTTP_ADDR=:8081 MESSAGE_ACCOUNTS_FILE=./accounts.json go run ./cmd/message-gateway)
(cd ../message-gateway && set -a && source .env && set +a && \
  FAKE_NAPCAT_ADDR=:${NAPCAT_ONEBOT_PORT:-3001} go run ./cmd/fake-napcat)

# 5. Export environment variables and start the backend (:8080)
set -a
source .env
set +a
export CLINIC_DB_DSN='postgres://clinic:clinic@127.0.0.1:5432/clinic?sslmode=disable'
export REDIS_ADDR=127.0.0.1:6379
export CAS_SERVER_URL=http://127.0.0.1:9999
export APP_BASE_URL=http://127.0.0.1:5173
go run .
```

### Storage Integration Tests

The RustFS integration test suite (`tests/storage`) is opt-in and runs against a live S3/RustFS endpoint where `STORAGE_TEST_BUCKET` already exists and the supplied credentials have read/write/delete permissions under the `temporary/` prefix:

```bash
STORAGE_TEST_ENDPOINT=http://127.0.0.1:9000 \
STORAGE_TEST_BUCKET=clinic-photos-dev \
STORAGE_TEST_REGION=us-east-1 \
STORAGE_TEST_ACCESS_KEY_ID=your-access-key \
STORAGE_TEST_SECRET_ACCESS_KEY=your-secret-key \
go test ./tests/storage -run TestRustFSIntegration -v
```
