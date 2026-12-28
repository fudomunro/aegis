# Data hygiene

Status: **Phase 1 landed** — shared seam vocabulary (`internal/shared/hygiene.go`),
the connector-declared `HygieneProvider` seam (`internal/connectors/hygiene.go`),
shared deduplication primitives (`internal/kinds`), the durable SQLite store
(`internal/core/hygiene`), and the admin-only `/v1/admin/hygiene/*` HTTP API
(`internal/admin/hygiene_admin.go`). Scheduled and queued execution through
`internal/syncjobs` (Phase 2), admin UI panels (Phase 3), and concrete
connector checks (Phases 4–5) follow on this contract.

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
  onboarding and local import store specs).
- **Shared seam vocabulary.** Stdlib-only contract shapes
  (`HygieneCheckSpec`, `HygieneRuleField`, `HygieneCheckConfig`,
  `HygieneItemRef`, `CleanupOpportunity`, `HygieneApplyResult`) and pure
  validation/predicate helpers live in `internal/shared/hygiene.go`.
- **Shared kind-level deduplication.** Pure normalization, token similarity,
  duplicate grouping, and deterministic opportunity fingerprinting live in
  `internal/kinds` beside identity and merge helpers so connectors serving the
  same library kind share consistent matching behavior without leaking domain
  rules into `internal/shared`.
- **Aegis-internal metadata.** Enabled check configurations, rule settings, and
  generated cleanup opportunities are persisted in SQLite (co-located with the
  sync job queue and copy ledger by default) by `internal/core/hygiene`.
  Neither the hub (`internal/core`) nor `internal/syncjobs` names any
  provider or built-in kind.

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

- **Explicit registration, no `init()`.** The hub and admin surface discover
  checks across the configured connector registry via
  `connectors.CollectHygieneChecks` and `connectors.FindHygieneCheck`.
- **`DetectHygiene` is strictly read-only.** It queries one connected service
  upstream and returns candidate `CleanupOpportunity` values without mutating
  upstream data.
- **`ApplyHygiene` executes approved cleanups upstream.** Connectors whose check
  declares `CanApply: false` return `connectors.ErrHygieneReadOnly`, and the
  admin API rejects approval requests for read-only checks cleanly.

---

## Single-service-first scope

Every hygiene check belongs to a single connected service and must work well
even when only one connected service provides that library kind (for example,
finding duplicate payees within a single budgeting service or duplicate cards
within a single address book). Cross-service awareness is welcome where
helpful, but cross-service-first deduplication is explicitly not required.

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
- **Audit-logged state changes.** Updating a hygiene check configuration and
  dismissing or approving a cleanup opportunity are recorded in structured logs
  and the durable audit log using redacted identifiers only (never rule values
  or payloads).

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
  against that revision so a concurrent re-run cannot swap the proposed fix
  between review and execution; mismatches answer `409 Conflict` with zero
  upstream writes.

---

## Execution model (`syncjobs` roadmap)

Phase 1 establishes the domain contract, durable store, and admin-only HTTP
surface, supporting direct on-demand execution through the registered
connector seam while exposing an optional `admin.HygieneRunner` seam. In Phase
2, scheduled hygiene checks and approved cleanup applications are wired into
`internal/syncjobs` so recurring runs and upstream mutations execute durably on
the background queue without tying up HTTP request lifetimes.

---

## Connector-level read-only posture

Some upstream services only expose read APIs (or a connector may declare
`CanApply: false` for a detection-only check). In that posture:

- Aegis still detects and surfaces **cleanup opportunities** with clear
  human-readable guidance (`action_label`, `reason`, and item references), but
  rejects `approve` requests cleanly rather than attempting an upstream write.
- Aegis **does not** invent a local normalization overlay for read-only
  connectors. Canonical data stays on the source service (see
  [`glossary.md`](glossary.md) and [`data-ownership.md`](data-ownership.md)); if
  a read-only connector cannot execute a fix upstream or upstream state drifts
  outside Aegis, that drift is treated as an accepted risk rather than a
  blocker.

---

## Admin API routes

All routes require admin authentication and live exclusively on the admin
listener (see [`api.md`](api.md)):

| Route | Method | Purpose |
|-------|--------|---------|
| `/v1/admin/hygiene/checks` | `GET` | List declared checks merged with persisted config and pending opportunity counts |
| `/v1/admin/hygiene/checks/{service}/{check_id}` | `PUT` | Enable/disable a check and update its validated rules and cadence |
| `/v1/admin/hygiene/checks/{service}/{check_id}/run` | `POST` | Trigger an on-demand check run |
| `/v1/admin/hygiene/opportunities` | `GET` | List cleanup opportunities (`?service=&kind=&check_id=&status=`) |
| `/v1/admin/hygiene/opportunities/{id}/approve` | `POST` | Approve a pending cleanup opportunity (refused cleanly for read-only checks) |
| `/v1/admin/hygiene/opportunities/{id}/dismiss` | `POST` | Dismiss a pending cleanup opportunity |
