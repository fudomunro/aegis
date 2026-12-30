# Data coverage

How completely Aegis captures the user's data across library kinds, connected
services, and fields — turning the question *"where is my data?"* into a
continuous, declaration-driven assessment rather than a guess.

Distinct from adjacent concepts (see [`glossary.md`](glossary.md)):

| Concept | Answers | Moves when |
|---------|---------|------------|
| **Data coverage** | What data is missing across kinds, configured services, and connected connectors, and what work closes the gap? | Services connect, data is imported, grants change, or check-ins record missing sources |
| **Connection maturity** | How completely does one connector cover the kinds and fields its service offers in code? | Connector code changes |
| **Data ownership** | Has the user confirmed that Aegis holds all the data of one library kind they care about? | User ingests more or confirms/reopens in `ownership.json` |
| **Data hygiene** | How clean and consistent is captured data inside a connected service? | Hygiene checks run and approved cleanups apply |
| **Sync maintenance** | Are connectors reliable and healthy over time? | Sync failures, drift canaries, and freshness degradation |

---

## Gap classes and resolution paths

Aegis separates gaps that an operator can resolve immediately in the admin UI
from gaps that require Aegis code or connector work — so the engineering
backlog is never polluted with setup clicks:

| Category | Resolved by | Examples |
|----------|-------------|----------|
| `setup_gap` | Admin UI action (`connect` / `setup` / `import`) | Service needs OAuth, token expired, required `oauth_scopes` missing, or an active shared OAuth connection has an unconfigured sibling service |
| `capture_gap` | Admin UI action (`connect` / `import` / `sync` / `review`) | Library kind with zero sources under management, empty local import store, empty mail archive for an active mail ingest source, or stale/missing copy freshness |
| `grant_gap` | Admin UI action (`grants`) | Kind has sources under management whose agent data grant is `none`, or agents were recently denied access in the last 24 hours |
| `ownership_gap` | Admin UI action (`confirm`) | Library kind not yet confirmed complete in `ownership.json` |
| `connector_gap` | Code work (**coverage work item**) | A **currently connected or imported** service declares unsupported kinds (`Supported: false`) or unpopulated neutral-model fields (`FieldCoverage.Supported == false`) in `ConnectionMaturityCatalog()` |
| `support_gap` | Code work (**coverage work item**) | A data source or kind reported missing in a **coverage check-in** that Aegis does not support yet |

---

## Declaration-driven architecture

Following Aegis's **declare, don't render** rule:

- **Kind discovery aliases** live beside each `LibraryKind` in
  `internal/kinds` (and optional `discovery_aliases` in user-defined kind
  schemas) so `internal/core` and `internal/admin` never switch on built-in
  kind IDs.
- **Connector coverage declarations** live beside each connector in
  `internal/connectors` (`ConnectionMaturity.Connection`, `KindMaturity.LibraryKind`,
  `WorkKind`, `WorkHint`, `SkipCoverage`).
- **Seam vocabulary** lives in `internal/shared/coverage.go` (stdlib-only
  shapes, pure predicates, deterministic gap ID/signature formatting, and
  privacy scrubbing).
- **Local store** lives in `internal/core/coverage/store.go`, persisted as
  `<data-dir>/coverage.json` (`0600`, atomic write, empty path disables
  persistence, fail-open on read).

---

## Coverage check-in and local parsing

A **coverage check-in** captures the operator's response to *"Did Aegis
capture all your data today?"* (`POST /v1/admin/coverage/checkin`):

- **Deterministic local parser (default).** Runs entirely in-process over the
  declared kind aliases, connector catalog, service title aliases, local
  import store specs, mail sources, and provider-neutral domain hints. Requires
  no external LLM calls and sends no user text off the instance.
- **Pluggable `CoverageParser` seam.** Callers or future opt-in deployments
  may inject a custom parser (for example an operator-enabled local/tailnet
  model); parser failures fail open to the deterministic local parser.
- **No dropped mentions.** Recognized already-supported services become
  immediate capture actions (`capture_now`), unsupported kinds on connected
  services and unrepresented domains become scrubbed `code_opportunities`
  (`support_gap` / `connector_gap`), and unmatched clauses are still surfaced
  both in `unmatched_mentions` and as candidate `support_gap` proposals.

---

## Privacy and public-repository scrubbing

The Aegis repository may be public, and an operator's check-in response can
mention private accounts, people, or local files. Two boundaries enforce
privacy:

1. **Raw check-in prose stays local (`0600`).** `coverage.json` under
   `<data-dir>` stores the raw response locally so the operator can review
   history, while admin audit entries record only redacted action labels
   (`coverage.checkin`) and never raw text.
2. **Exported work items and coverage bundles are scrubbed.** Every text field
   in a `CoverageWorkItem` and in `<data-dir>/maintenance/coverage-<UTC>.json`
   passes through `shared.ScrubCoverageText` (removing emails, bearer tokens,
   secret key-value pairs, OAuth token prefixes, tailnet headers, and local
   filesystem paths) and raw check-in responses are never copied into exported
   bundles.

---

## Admin API routes

All routes require admin authentication on the in-tailnet admin listener and
are excluded from the published API listener allowlist (mutating routes are
CSRF-guarded):

| Route | Method | Purpose |
|-------|--------|---------|
| `/v1/admin/coverage` | `GET` | Live `CoverageAssessment` across kinds, services, and gaps |
| `/v1/admin/coverage/checkin` | `POST` | Submit a coverage check-in, parse missing data, and return actions + code opportunities |
| `/v1/admin/coverage/gaps/{id}/dismiss` | `POST` | Mark a gap not relevant to this instance |
| `/v1/admin/coverage/gaps/{id}/reopen` | `POST` | Restore a dismissed gap to `open` |
| `/v1/admin/coverage/gaps/{id}/queue` | `POST` | Approve a code gap (`connector_gap` / `support_gap`) as a queued work item |
| `/v1/admin/coverage/tickets` | `POST` | Record GitHub issue numbers and URLs reported back by external tooling |
| `/v1/admin/maintenance/coverage` | `GET` | Build and inspect a redacted `CoverageBundle` in memory |
| `/v1/admin/maintenance/coverage` | `POST` | Write the redacted `CoverageBundle` as `<data-dir>/maintenance/coverage-<UTC>.json` (`0600`) |

---

## Non-goals

- **A parallel defect tracker.** GitHub issues remain the single work tracker
  for engineering tasks; `coverage.json` stores only local check-ins, gap
  preferences, and ticket reference pointers.
- **GitHub credentials or `exec` inside Aegis.** Issue filing and automated
  fix loops run outside the application in `cmd/aegis-dashboard` using the
  operator's `gh` CLI authentication, matching [`sync-maintenance.md`](sync-maintenance.md).
- **Auto-ticketing operator setup gaps.** Missing logins, empty import stores,
  and disabled grants stay as admin UI calls to action rather than GitHub
  issues.
- **Blocking agent reads.** Coverage assessment is strictly fail-open and
  never gates `/me/*` reads.
