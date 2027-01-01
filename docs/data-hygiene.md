# Data hygiene

Status: **Phase 5 landed** — shared seam vocabulary (`internal/shared/hygiene.go`),
the connector-declared `HygieneProvider` and optional `HygieneDryRunner`
seams (`internal/connectors/hygiene.go`), shared deduplication primitives
(`internal/kinds`, including within-service contact duplicate grouping and
merged contact previews), the durable SQLite store (`internal/core/hygiene`),
durable queued execution and recurring scheduling through `internal/syncjobs`
(`internal/syncjobs/hygiene_runner.go`), the admin-only `/v1/admin/hygiene/*`
HTTP API (`internal/admin/hygiene_admin.go`), the declaration-driven admin
UI (`internal/admin/web/admin.html`, served at `/hygiene`), and concrete
upstream connector checks:

- **YNAB duplicate-payee hygiene check** (`duplicate-payees` on `ynab`, documented in [`connect/ynab.md`](connect/ynab.md)).
- **Contacts duplicate hygiene check** (`duplicate-contacts` on `google`, `microsoft-contacts`, and `dav-contacts`, documented in [`connect/google-contacts.md`](connect/google-contacts.md), [`connect/microsoft-contacts.md`](connect/microsoft-contacts.md), and [`connect/caldav-carddav.md`](connect/caldav-carddav.md)).

Related product rules: named-service connectors; admin listener stays in-tailnet
and never published; Aegis does not store media (canonical content stays on the
source service); secrets omitted from API responses; no provider literals in
the hub or `syncjobs`.

See [`glossary.md`](glossary.md) for the canonical terms **data hygiene**,
**hygiene check**, and **cleanup opportunity**.

---

## Ownership and boundaries

- **Connector-owned declarations and operations.** A connected service declares
  its hygiene checks, rule input schemas, detection logic, and upstream apply
  logic through the optional `HygieneProvider` interface in
  `internal/connectors` (the same declare-don't-render pattern as connector
  onboarding and local import store specs). Connectors that can validate an
  apply plan upstream without mutating state may also implement the optional
  `HygieneDryRunner` interface.
- **Shared seam vocabulary.** Stdlib-only contract shapes
  (`HygieneCheckSpec`, `HygieneRuleField`, `HygieneCheckConfig`,
  `HygieneItemRef`, `CleanupOpportunity`, `HygieneApplyResult`,
  `HygieneRetryAfter`) and pure validation/predicate helpers live in
  `internal/shared/hygiene.go`.
- **Shared kind-level deduplication.** Pure normalization, token similarity,
  duplicate grouping, and deterministic opportunity fingerprinting live in
  `internal/kinds` beside identity and merge helpers so connectors serving the
  same library kind share consistent matching behavior without leaking domain
  rules into `internal/shared`.
- **Aegis-internal metadata.** Enabled check configurations, rule settings, and
  generated cleanup opportunities are persisted in SQLite (co-located with the
  sync job queue and copy ledger by default) by `internal/core/hygiene`.
  Neither the hub (`internal/core`), the admin surface, nor `internal/syncjobs`
  names any provider or built-in kind.

---

## Connector-declared seam

Connectors that support data hygiene implement `connectors.HygieneProvider`:

```go
type HygieneProvider interface {
    HygieneChecks() []shared.HygieneCheckSpec
    DetectHygiene(ctx context.Context, checkID string, rules map[string]any) ([]shared.CleanupOpportunity, error)
    ApplyHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error)
}
```

Connectors that support server-side dry-run validation may also implement:

```go
type HygieneDryRunner interface {
    DryRunHygiene(ctx context.Context, opp shared.CleanupOpportunity) (shared.HygieneApplyResult, error)
}
```

- **Explicit registration, no `init()`.** The hub and admin surface discover
  checks across the configured connector registry via
  `connectors.CollectHygieneChecks` and `connectors.FindHygieneCheck`.
- **`DetectHygiene` is strictly read-only.** It queries one connected service
  upstream and returns candidate `CleanupOpportunity` values without mutating
  upstream data.
- **`ApplyHygiene` executes approved cleanups upstream.** Connectors whose check
  declares `CanApply: false` return `connectors.ErrHygieneReadOnly`, and the
  admin API rejects approval requests for read-only checks cleanly rather than
  enqueuing doomed work. When the target upstream items were already deleted or
  merged before execution (for example after a restart or manual cleanup), a
  connector signals idempotent success via `AlreadyApplied: true` or
  `shared.ErrHygieneAlreadyApplied` rather than failing.
- **Rate-limit pacing and bounded sub-steps.** Connectors live below
  `internal/syncjobs`, so they surface upstream 429 `Retry-After` windows
  through `shared.HygieneRetryAfter` (and paced continuation or bounded
  multi-step apply chains through `NextCursor`, `Done`, and `RetryAfter` on
  `shared.HygieneApplyResult`). Connectors read the active continuation cursor
  via `shared.HygieneApplyCursor(ctx)` without mutating the reviewed
  opportunity's `ActionPayload`.

---

## Single-service-first scope

Every hygiene check belongs to a single connected service and must work well
even when only one connected service provides that library kind (for example,
finding duplicate payees within a single budgeting service or duplicate contact
cards within a single connected Google Contacts, Microsoft Contacts, or CardDAV
address book). Cross-service awareness is welcome where helpful, but
cross-service-first deduplication is explicitly not required.

---

## Admin-only write perimeter

All `/v1/admin/hygiene/*` routes live strictly on the management surface behind
`AdminMiddleware` and body limits, and are excluded from the published API
listener allowlist (see [`external-access.md`](external-access.md)):

- **Admin principals only** (admin API key or allowed tailnet login on the
  in-tailnet admin listener). Agent keys, invite tokens, and third-party app
  tokens are refused (`403` on the admin listener, `404` on the published API
  listener).
- **No agent-facing hygiene routes.** Hygiene configuration, check runs,
  approvals, and dismissals are never exposed under `/me/*` and cannot be
  authorized through agent data grants.
- **CSRF and body caps.** Mutating routes (`PUT`, `POST`) go through
  `csrfGuard` (same-origin / `application/json` enforcement for browser
  callers) and `shared.MaxAdminBodyBytes`.
- **Redacted audit-logged state changes.** Check configuration updates, manual
  run triggers, opportunity approvals (single and batch), and dismissals are
  recorded in structured logs and the durable audit log (`surface: "admin"`).
  Completed and failed apply executions are recorded by the sync pipeline
  (`surface: "sync"`). Audit rows carry redacted identifiers and fixed action
  labels only — never OAuth tokens, secrets, rule values, or raw financial or
  contact payloads — and never inflate agent access counters.

---

## Durable store and lifecycle

Check configurations (`hygiene_check_configs`) and generated cleanup
opportunities (`cleanup_opportunities`) are stored in SQLite, co-located with
`sync_jobs.db` / `copy_ledger.db` by default:

- **Empty-path-disables and fail-open on read.** Opening the store with an empty
  path returns a disabled store; reads on a nil or disabled store return empty
  results without error, while admin writes report the disabled state clearly
  (`503 Service Unavailable`).
- **Deterministic fingerprints and reviewed revisions.** Every cleanup
  opportunity is keyed by `UNIQUE(service, check_id, fingerprint)` for stable
  dismissal history, alongside a store-computed `revision` digest over the
  reviewed and executable fields (`summary`, `reason`, `items`, `action_label`,
  `action_payload`). Review state (`status`, `error`, `resolved_at`) and
  `revision` are strictly store-owned on detection: newly detected rows always
  start as `pending` with no error or resolution timestamp. Upserting results
  from a check run:
  1. inserts newly detected opportunities as `pending` with a computed
     `revision`,
  2. preserves `applied` and `dismissed` opportunities for unchanged
     fingerprints so dismissed suggestions stay dismissed,
  3. updates still-`pending` opportunities whose details or action payload
     changed (recomputing `revision` while keeping the stable ID),
  4. removes stale `pending` opportunities for `(service, check_id)` that were
     no longer detected upstream, while leaving `applied`, `dismissed`, and
     `failed` history intact.
- **Reviewed-revision approval.** Approving a cleanup opportunity requires the
  caller to echo the `revision` returned when the opportunity was reviewed
  (`POST /v1/admin/hygiene/opportunities/{id}/approve` with
  `{"revision": "..."}`). The store verifies and claims the row atomically
  against that revision and persists `approved_revision` on the row; every
  worker step verifies that the stored proposal still matches the pinned
  `approved_revision` so a worker can only execute the exact proposal the admin
  reviewed. Mismatches answer `409 Conflict` with zero upstream writes. Batch
  approval (`POST /v1/admin/hygiene/opportunities/approve`) requires a
  client-supplied revision for every ID in `{"ids":[...],"revisions":{...}}`
  and applies the same per-item validation (missing revisions answer `400`,
  stale revisions answer `409`).

---

## Queued execution, scheduling, and cache invalidation

Hygiene scans and approved cleanup applications execute asynchronously on the
durable sync queue (`internal/syncjobs`) so provider latency, rate limits, and
long multi-step operations never tie up HTTP request lifetimes:

- **Job types.** Two queue job types live in `internal/syncjobs/jobs.go`:
  - `hygiene_check` — scans one enabled `(service, check_id)` using its
    configured rules, reconciles cleanup opportunities in the store, records
    progress counts (`opportunities_found`, `opportunities_new`,
    `opportunities_cleared`), and updates `last_run_at`, `last_error`, and
    `last_job_id`.
  - `hygiene_apply` — executes one admin-approved cleanup opportunity against
    its upstream connector. Reserved strictly for the dedicated admin approval
    flow: generic `POST /v1/admin/sync` and unapproved `JobStore.Enqueue` calls
    reject `hygiene_apply` (`400` / `ErrSyncApprovalRequired`), and the worker
    never auto-claims unapproved `pending` rows.
  Both runners are registered kind-agnostically in `Runners.Register` and stay
  provider-free. They participate automatically in per-service and global pause
  (`POST /v1/admin/sync/pause`), job rollups (`GET /v1/admin/sync`),
  Prometheus sync metrics (with bounded labels — never `check_id` or
  `opportunity_id`), and cancellation (`POST /v1/admin/sync/{id}/cancel`,
  which durably cancels the job and restores an in-progress apply opportunity
  back to `pending`).
- **Approval atomicity, orphan recovery, retries, and chained steps.** When
  the hygiene store and sync queue share one SQLite database, claiming an
  opportunity as `applying` and enqueuing its `hygiene_apply` job commit in a
  single transaction so a crash or error cannot strand an opportunity. On
  startup/reopen (and on admin `/approve` or `/dismiss`), any orphaned
  `applying` row without a live job is recovered back to `pending`. Worker
  shutdown (`Stop`) and lease loss keep `status=applying` and the pinned
  `approved_revision` intact (returning the job cleanly to `queued` without
  burning an attempt) so a subsequent scan cannot alter what a retry executes.
  `hygiene_check` and `hygiene_apply` classify network, 5xx, and 429 errors
  (honoring `Retry-After` surfaced via `SyncRetryAfter` or
  `HygieneRetryAfter`) as retryable, while unauthorized, unknown service/check,
  blocked service, and unsupported connector errors park terminally. On
  retryable apply failures, the opportunity stays `applying` with a redacted
  error summary until either a retry succeeds or attempts exhaust and
  transition it to `failed`. Multi-step apply chains persist their pinned
  `approved_revision`, continuation cursor, and accumulated modified IDs in the
  job payload so long runs resume cleanly across restarts. With `dry_run: true`,
  `hygiene_apply` validates the plan (calling `DryRunHygiene` when implemented,
  or validating locally without calling `ApplyHygiene`) without mutating
  upstream data, changing opportunity status to `applied`, or invalidating
  caches, and redacts connector dry-run errors before persisting or logging
  them.
- **Recurring schedules.** Enabling a hygiene check with `every_seconds > 0` in
  `PUT /v1/admin/hygiene/checks/{service}/{check_id}` upserts an enabled
  `hygiene_check` schedule row in `sync_schedules` keyed on
  `(kind, "hygiene_check", service, check_id)`. Disabling the check or setting
  `every_seconds = 0` removes that schedule row. Defaults remain disabled until
  explicitly enabled by the user. Scheduled ticks enqueue on the same
  idempotency key `(kind, "hygiene_check", service, check_id)` as manual runs,
  so overlapping ticks never stack duplicate scans. Applying a cleanup
  opportunity is never scheduled automatically — schedule creation rejects
  `hygiene_apply` and every apply requires explicit admin approval.
- **Cache invalidation.** When a real (non-dry-run) `hygiene_apply` succeeds,
  the runner invalidates the affected library kind and service caches
  (`InvalidateLibraryKind(kind)` and `InvalidateService(service)`) so
  `/me/{kind}` and admin library views immediately reflect the cleaned-up
  upstream data while unrelated services and resolution caches stay intact.
- **Sync operation log.** Completed and failed `hygiene_check` and
  `hygiene_apply` runs are recorded durably in the append-only `sync_operations`
  table (30-day default retention, surviving queue re-enqueues and 7-day job
  pruning). `hygiene_check` runs are always classified as `effect: "read"`;
  `hygiene_apply` dry runs (`dry_run: true`) are also always classified as
  `effect: "read"`; idempotent `already_applied` runs with zero upstream
  mutations are recorded as `effect: "read"`; and live applies record `delete`,
  `write`, or `write_delete` according to the connector's declared effect and
  standardized mutation counters (`deleted`, `merged`, `updated`, `renamed`).
  Operators can inspect them via `GET /v1/admin/sync/operations?job_type=hygiene_check,hygiene_apply`,
  `GET /v1/admin/sync/summary`, and the `/sync` admin surface.
- **Disabled sync queue.** Triggering `/run` or `/approve` (single or batch)
  when the sync queue is disabled answers `503 Service Unavailable` rather
  than blocking the HTTP request. Dismissing a cleanup opportunity works even
  when the sync queue is disabled.

---

## Connector-level drift posture and read-only connectors

- **Targeted upstream mutation only.** Applying an approved cleanup mutates the
  targeted upstream connector only. Read-only connectors and sync-group members
  without delete propagation may drift out of sync relative to the cleaned-up
  source; that drift is already visible through existing copy freshness and
  convergence status and is accepted for now rather than blocking hygiene. In
  particular, merging or deleting a duplicate contact card on one connected
  address book may leave read-only or non-delete-propagating contact sync
  members out of sync until delete propagation lands — visible through existing
  freshness and convergence status.
- **Read-only posture and write scopes.** Some upstream services only expose
  read APIs (or a connector may declare `CanApply: false` for a detection-only
  check), and OAuth connections may be authorized with read-only scopes (for
  example, Google `contacts.readonly` or Microsoft `Contacts.Read`, or read-only
  CardDAV credentials). In that posture:
  - Aegis still detects and surfaces **cleanup opportunities** with clear
    human-readable guidance (`action_label`, `reason`, merged contact preview,
    and item references), while `/me/{kind}` agent reads stay unaffected.
  - When an admin attempts to apply a cleanup without write scopes or write
    credentials, Aegis fails the apply cleanly as a terminal error with
    actionable scope guidance (never retrying doomed writes) rather than
    overwriting data or looping.
  - Aegis **does not** invent a local normalization overlay for read-only
    connectors. Canonical data stays on the source service (see
    [`glossary.md`](glossary.md) and [`data-ownership.md`](data-ownership.md)).

---

## Admin API routes

All routes require admin authentication and live exclusively on the admin
listener (see [`api.md`](api.md)):

| Route | Method | Purpose |
|-------|--------|---------|
| `/v1/admin/hygiene/checks` | `GET` | List declared checks merged with persisted config and pending opportunity counts |
| `/v1/admin/hygiene/checks/{service}/{check_id}` | `PUT` | Enable/disable a check, update validated rules/cadence, and arm or disarm its recurring schedule |
| `/v1/admin/hygiene/checks/{service}/{check_id}/run` | `POST` | Enqueue an idempotent `hygiene_check` job and return the job record (`503` when the sync queue is disabled) |
| `/v1/admin/hygiene/opportunities` | `GET` | List cleanup opportunities (`?service=&kind=&check_id=&status=`) |
| `/v1/admin/hygiene/opportunities/approve` | `POST` | Batch approve (`{"ids":[...],"revisions":{...},"canonical_names":{...}}`) — requires a client-supplied reviewed revision per ID, supports optional per-ID `canonical_names` overrides, validates each item, and queues one `hygiene_apply` job per approved opportunity |
| `/v1/admin/hygiene/opportunities/{id}/approve` | `POST` | Approve a reviewed cleanup opportunity (`{"revision":"...","canonical_name":"...","dry_run":true}` — `canonical_name` and `dry_run` optional), transition status to `applying`, and enqueue an idempotent `hygiene_apply` job (`400` for read-only checks, `409` on revision mismatch, `503` when the sync queue is disabled) |
| `/v1/admin/hygiene/opportunities/{id}/dismiss` | `POST` | Dismiss a pending or failed cleanup opportunity and record an audit entry |

---

## Admin UI

Data hygiene lives inside the **Maintenance** section of the admin UI at the
durable SPA route `/hygiene` (served by `internal/admin/web/admin.html` behind
`AdminMiddleware` and excluded from the published API listener allowlist):

- **Navigation and visibility.** Reachable from **Maintenance → Data hygiene**
  (`/hygiene` or `/maintenance?view=hygiene`), a direct action in the **Needs
  your attention** list on **Overview**, and a subtle pending-count badge on the
  single **Maintenance** tab (plus inline count on the Data hygiene sub-tab and
  per-library-kind chips on Library) shown only when pending cleanup opportunities
  exist. When everything is clean or hygiene storage is disabled, Library shows
  no hygiene badge or clutter.
- **Cleanup opportunities first, checks second.** Cleanup opportunities appear
  at the top of `/hygiene`, while hygiene checks render below in a compact,
  collapsible section where rule and schedule controls stay folded under
  **Configure rules & schedule** until opened. The checks panel loads
  `GET /v1/admin/hygiene/checks`, groups checks by service, and renders each
  check's rule inputs generically from its declared `rules` (`bool`, `int`,
  `string`, and `string[]` with declared labels, descriptions, placeholders, and
  defaults). Operators can enable or disable each check, save rules and schedule
  cadence (manual / hourly / daily / weekly), and trigger **Run check now** with
  live job status polling showing last run time, last error, next scheduled run,
  and pending opportunity count. Clear empty and disabled notices appear when no
  connector declares checks yet, when hygiene storage is disabled, or when the
  sync job queue is disabled.
- **Cleanup opportunities review queue.** Loads
  `GET /v1/admin/hygiene/opportunities` with service, library kind, and status
  (`pending`, `applying`, `applied`, `dismissed`, `failed`, or all) filters. Each
  card renders service, library kind, declared check label, `summary`, `reason`,
  `items[]` (with validated `http://`/`https://` upstream deep links opening in
  a new tab), and declared `action_label`. Apply-capable opportunities
  (`can_apply: true`) offer inline confirmation before **Approve** (including an
  optional canonical display name input when the check declares
  `supports_canonical_rename: true`), inline **Edit canonical name** editing
  with **Reset** and live preview, optional **Dry run** preview (`dry_run: true`,
  validating any custom canonical name without mutating upstream data), and
  **Dismiss**, while showing inline queued/running apply job state and dry-run
  results. Read-only checks
  (`can_apply: false`) show a clear note that the connector cannot apply changes
  automatically plus any declared upstream deep link instead of an Approve
  button. Multi-select checkboxes with **Approve selected** and **Dismiss
  selected** support working through duplicate groups in batch while echoing
  reviewed revisions on every approval.
- **Recent hygiene operations feed.** Below the cleanup opportunities queue, a
  **Recent hygiene operations** section shows the latest `hygiene_check` and
  `hygiene_apply` operations (including dry runs, upstream effects, mutation
  summaries, and outcomes) loaded from `GET /v1/admin/sync/operations?job_type=hygiene_check,hygiene_apply&limit=5`,
  with a direct link into `/sync?job_type=hygiene_check,hygiene_apply`.
- **Declare, don't render.** `admin.html` contains no provider-specific hygiene
  check copy, provider names in the hygiene panel, or built-in library kind
  branches. `TestAdminHTML_RestatesNoHygieneCopy` enforces this contract.
