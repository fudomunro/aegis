# Observability

Aegis exposes cheap probes, Prometheus metrics, and a durable access audit
trail so you can see who reached which data — including denials — after a
restart.

### Health probes

| Endpoint | Auth | Meaning |
|----------|------|---------|
| `GET /healthz` | none | Liveness: process and HTTP stack are up |
| `GET /readyz` | none | Readiness: config and token store are loaded (503 otherwise) |

Both return a tiny JSON body (`{"status":"ok"}` / `{"status":"ready"}`) and
never include config, tokens, or service inventory. Use them from a process
supervisor or local health check.

### Metrics (`GET /metrics`)

Prometheus text exposition format. **Auth required** (same credentials as
other protected APIs) because series include service ids and denial reasons.

| Series | Type | Labels |
|--------|------|--------|
| `aegis_process_start_time_seconds` / `aegis_process_uptime_seconds` | gauge | — |
| `aegis_hook_outcomes_total` | counter | `action` (`allow`, `modify`, `block`, `auth_fail`, `parse_fail`) |
| `aegis_access_total` | counter | `surface`, `target`, `decision` |
| `aegis_cache_events_total` | counter | `result` (`hit`/`miss`) |
| `aegis_permission_denials_total` | counter | `surface`, `target` |
| `aegis_audit_events_total` | counter | `decision` |
| `aegis_upstream_duration_seconds` | histogram | `service` |
| `aegis_sync_jobs_total` | counter | `job_type`, `state` |
| `aegis_sync_retries_total` | counter | `job_type`, `error_class` |
| `aegis_sync_job_duration_seconds` | histogram | `job_type`, `service` |
| `aegis_sync_queue_depth` | gauge | `state` |
| `aegis_sync_last_success_timestamp_seconds` | gauge | `kind`, `service` |

Counters are process-lifetime and **reset on restart**. That is reset-safe for
Prometheus: `rate()` / `increase()` treat a drop as a counter reset. Agent
identities are deliberately **not** used as label values (cardinality and
privacy); per-agent detail stays in the admin Map and the audit log.

Data-hygiene sync jobs (`hygiene_check` and `hygiene_apply`) and sync
delete propagation (`delete_propagate`, `tombstone_create`, `tombstone_restore`,
`tombstone_dismiss`) are observed automatically through the same `aegis_sync_*`
series (`aegis_sync_jobs_total`, `aegis_sync_retries_total`,
`aegis_sync_job_duration_seconds`, `aegis_sync_queue_depth`, and
`aegis_sync_last_success_timestamp_seconds`) and recorded in the durable sync
activity log (`GET /v1/admin/sync/operations` and `/v1/admin/sync/summary`,
with `delete_propagate` and hub deletes classified under upstream effect
`delete`) with bounded labels (`job_type`, `state`, `service`, `error_class`,
`kind`) — never `check_id`, `opportunity_id`, or `tombstone_id`.

Scrape example:

```bash
curl -H "Authorization: Bearer $ADMIN_KEY" "$AEGIS/metrics"
```

### Maintenance signals

Sync-maintenance observation bundles (`docs/sync-maintenance.md`). Same admin
scope as `/metrics` — the bundle names services and failure modes and must
not reach agent credentials.

| Endpoint | Method | Meaning |
|----------|--------|---------|
| `GET /v1/admin/maintenance/signals` | GET | Current signal bundle (JSON) |
| `POST /v1/admin/maintenance/signals` | POST | Capture: write the bundle under `<data-dir>/maintenance/`, return its path |

The bundle is self-contained: build stamp (`version`, `commit`, hostname),
sync-queue rollups (`counts`, `by_kind`, `by_job_type`, `by_service`), up to
20 recent failed jobs with scrubbed error text, and the per-kind copy
freshness rollup. Failure text is redacted (emails, credentials) and
truncated before it leaves the process; bundles never include
request/response bodies, library contents, tokens, or agent identities.
Files land as `signals-<UTC>.json` (0600); the scheduled scanner that reads
them may rotate old files.

```bash
# Capture a bundle to <data-dir>/maintenance/
curl -X POST -H "Authorization: Bearer $ADMIN_KEY" "$AEGIS/v1/admin/maintenance/signals"
```

The scanner (phase 2 of `docs/sync-maintenance.md`) runs in the maintenance
tool, outside the application: `aegis-dashboard scan -repo owner/name
-bundles <data-dir>/maintenance` clusters bundle failures by normalized
signature and tickets only recurrent evidence — two or more distinct
bundles — while freshness findings (stale/missing copies) ticket from the
latest bundle alone. **Tickets are GitHub issues** (label `sync-failure`,
deduped by a signature marker in the body), not a separate defect store: the
scanner rewrites only the evidence block on rescan and never touches triage
prose or labels. It uses the `gh` CLI, so neither the instance nor the tool
needs a GitHub token of its own; an empty `-repo` scans without ticketing
and reports ticketable clusters as `disabled`. The instance-bound halves
run on a host cron — capture and scan hourly:

```cron
0 * * * * curl -sS -X POST -H "Authorization: Bearer $ADMIN_KEY" "$AEGIS/v1/admin/maintenance/signals" >/dev/null
7 * * * * aegis-dashboard scan -repo owner/name -bundles "$DATA/maintenance" >/dev/null
```

The instance-free halves run on GitHub Actions three times a day
(`.github/workflows/maintenance.yml`), and never touch a live Aegis, a
provider, or credentials — only the `gh` CLI. `aegis-dashboard canary`
drives the connector functionality against the mock connector in-process
and files a `sync-failure` ticket when the behavior regresses (the run goes
red beside the ticket, so the run history reads as the canary's health).
Ticket intake is the phase 3 pickup: `aegis-dashboard intake` lists open
`sync-failure` tickets the `ready` label says carry a complete repro
bundle and prints them as fix-cycle work orders, oldest first —
including the fixture/repro-test paths and the expected/actual shape that
defines "fixed". The workflow publishes the pickup queue in its run
summary; the report is also the work-order feed a scheduled agent driver
consumes to start fix cycles without a human initiating each one.

The maintenance dashboard makes this work visible — as a separate tool, not
an application surface. The published dashboard regenerates at
every release from the repo's issue record and lives on the marketing site
(`site/maintenance/`, see `docs/sync-maintenance.md`). For an instance
view, run the same tool over the captured bundles —
`aegis-dashboard -repo owner/name -bundles <data-dir>/maintenance -out
<data-dir>/maintenance/dashboard -private` — which builds an index plus one
page per service connection with capture history, the maintenance record
(sync tickets and historical fixes scraped from repo issues), and success /
stability / confidence marks derived from that record (fix rate, quietness,
record depth — maintenance responsiveness, not live sync outcomes). A
scrape failure fails the build by default so an empty record never
overwrites a good one; `-allow-scrape-failure` notes the gap instead.
Services backed by the drift-injection harness are annotated so their
deliberately low stability reads as test activity. Open `index.html` in a
browser, or publish the directory as static files.

### Coverage maintenance bundles

Data-comprehensiveness snapshots follow the same admin-scoped, redacted bundle
posture as sync-maintenance signals (see [`data-coverage.md`](data-coverage.md)).
The bundle contains build stamps, rolled-up coverage counts, queued engineering
work items, open code-coverage candidates, and dismissed gap signatures. Raw
operator check-in prose, tokens, hostnames, and local filesystem paths are
never included.

| Endpoint | Method | Meaning |
|----------|--------|---------|
| `GET /v1/admin/maintenance/coverage` | GET | Current redacted coverage bundle (JSON) |
| `POST /v1/admin/maintenance/coverage` | POST | Capture: write the bundle under `<data-dir>/maintenance/coverage-<UTC>.json` (`0600`), return its path |

```bash
# Capture a redacted coverage bundle under <data-dir>/maintenance/
curl -X POST -H "Authorization: Bearer $ADMIN_KEY" "$AEGIS/v1/admin/maintenance/coverage"
```

### Sync activity log

Durable, append-only **sync operation** log stored in the `sync_operations`
table co-located with `sync_jobs` and `copy_ledger.db` (or `-sync-jobs`). Unlike
the mutable `sync_jobs` queue — which deduplicates on `idempotency_key`, resets
progress on re-enqueue, and prunes finished rows after 7 days — each **sync
operation** survives re-enqueues and 7-day job pruning and is retained for 30
days by default (`-sync-op-retention-days` / `AEGIS_SYNC_OP_RETENTION_DAYS`,
pruned during worker housekeeping). Synchronous local import store runs
(`POST /v1/admin/{store}/import`) are recorded here as read-only `local_import`
operations alongside mail ingest, Takeout snapshot imports, mirror/converge
runs, freshness checks, canaries, conflict resolutions, and hygiene checks and
applies.

Each record carries structured, provider-neutral, redacted metadata: timestamps
and `duration_ms`, optional `job_id`, `trigger` (`schedule`, `manual`,
`approval`, `conflict_resolve`, `sync_now`, `system`), concrete target `service`
(including per-target fan-out records emitted by `converge`) and optional
`source_service`, library `kind`, `job_type`, optional `check_id`, upstream
`effect` (`read`, `write`, `delete`, or `write_delete`), `outcome` (`succeeded`,
`partial`, `failed`, `canceled`), `dry_run`, bounded numeric `counts`
(`examined`, `created`, `updated`, `deleted`, `skipped`, `failed`, `merged`,
`renamed`, and runner-declared summary counters), a concise redacted `summary`,
and optional redacted `error` / `error_class`. Dry-run executions
(`dry_run: true`) are always classified as `effect: "read"`.

- **Fail-open:** operation-log write errors never block sync execution or
  library reads.
- **Redacted only:** raw upstream HTTP bodies, OAuth tokens, secrets, and full
  financial or contact payloads are never stored.
- **Admin-only access:** exposed exclusively on the in-tailnet admin listener
  (`GET /v1/admin/sync/operations` and `GET /v1/admin/sync/summary`, plus
  Maintenance → Sync & changes at `/sync`) and excluded from the published API
  listener allowlist.
  Distinct from Prometheus `/metrics`, `audit_log.db`, and
  `/v1/admin/maintenance/signals`, which remain separate operational surfaces.

```bash
# Recent external writes and deletes over the last 7 days
curl -H "Authorization: Bearer $ADMIN_KEY" "$AEGIS/v1/admin/sync/operations?window=7d&effect=mutating"

# 24-hour rolled-up sync activity summary
curl -H "Authorization: Bearer $ADMIN_KEY" "$AEGIS/v1/admin/sync/summary?window=24h"
```

### Access audit log

Durable, append-only record of allowed and denied data access. Stored in
SQLite at `<data-dir>/audit_log.db`.

Each row is redacted like the in-memory access ring: agent login,
`app:<id>`, or `scope:<id>` (external principals holding invite tokens),
surface (`library` / `service` / `auth` / …), target (service id or library
kind), the resolved kind for policy, decision, a short reason (`permission`, `app_scope`,
`service_blocked`, `auth`, `rate_limited`), and the resolved `client_ip`
(trusted-proxy aware — see [`configuration.md`](configuration.md)). **No
tokens, request bodies, query strings, or full paths.** Note that
`client_ip` is personal data: it is retained for the audit window above
and exposed through admin tooling — treat `audit_log.db` accordingly.

- **Retention:** 30 days by default (`-audit-retention-days`). Older rows are
 pruned on startup and periodically on write. A hard row cap (500k) drops the
 oldest rows first so a noisy agent cannot fill the disk.
- **Fail-open:** audit write errors never block agent requests.
- **Disable:** pass an empty `-audit-log` (explicitly set) to turn persistence off.

```bash
# Example: 90-day retention
./aegis... -audit-retention-days 90
```

Admin Library previews (`/v1/admin/library/{kind}`) are **not** audited as
agent access, matching Map counting rules. Similarly, data-hygiene management
and background execution events are recorded with `surface="admin"` (check
updates, manual run triggers, opportunity approvals, and dismissals) and
`surface="sync"` (completed and failed cleanup applies, agent `sync-pipeline`),
with redacted identifiers and fixed action reasons only — never tokens, rule
values, or upstream financial/contact payloads — and never inflate agent access
counters.

