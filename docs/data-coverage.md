# Data coverage

Helps answer *"where is my data?"* across the whole instance — assessing what
Aegis captures today, prompting the operator about what is missing (*"Did
Aegis capture all your data today?"*), and turning gaps Aegis cannot yet
capture into structured engineering work items.

## Relationship to data ownership

From the user's point of view, **data coverage** and
[`data-ownership.md`](data-ownership.md) ask the **same question** (*"where is
my data?"*) and share the **same long-term goal** (*"put all my data in
Aegis"*). They differ in the technical process they drive — and Aegis keeps
them unified rather than splitting the user's question in two:

- **Data ownership** (`ownership.json`, `/v1/admin/ownership`, `OwnershipStatus`)
  owns the per-kind completeness model (`under_management`, `unused_routes`,
  `freshness`, `agent_access`, `grant_disabled`, `source_issues`) and user
  confirmation (*"I have all my …"*).
- **Data coverage** (`coverage.json`, `/v1/admin/coverage`,
  `/v1/admin/maintenance/coverage`) builds directly on Data Ownership:
  - `CoverageAssessment.Kinds` embeds `OwnershipStatus` directly (no duplicate
    per-kind summary type, and no separate `ownership_gap` to dismiss).
  - Confirming kinds in a **coverage check-in** (`complete: true` or
    `confirm_kinds: […]`, including an affirmative *"Yes, Aegis captured all
    my data"* response) writes directly into `ownership.json` so the Library
    tab's *"I have all my …"* toggles and coverage check-ins share one source
    of truth; reopening a kind via `DELETE /v1/admin/ownership/{kind}`
    immediately surfaces in `GET /v1/admin/coverage`.
  - Data coverage adds the second half of *"put my data in Aegis"*: turning
    missing data that Aegis *cannot yet capture* into scrubbed **coverage work
    items** (`connector_gap`, `support_gap`) that drive GitHub issues and
    automated fix cycles.

Three other concepts stay distinct because they answer different questions:

| Concept | Question | Moves when |
|---------|----------|------------|
| **Connection maturity** | How completely does one connector cover the kinds and fields its service offers in code? | Connector code changes |
| **Data hygiene** | How clean and consistent is captured data inside a connected service? | Hygiene checks run and approved cleanups apply |
| **Sync maintenance** | Are connectors reliable and healthy over time? | Sync failures, drift canaries, and freshness degradation |

---

## Gap classes and resolution paths

Aegis separates gaps that an operator can resolve immediately in the admin UI
from gaps that require Aegis code or connector work — so the engineering
backlog is never polluted with setup clicks. (Empty or unconfirmed kinds
themselves live on `CoverageAssessment.Kinds` as `OwnershipStatus`, not as
duplicate gap entries.)

| Category | Resolved by | Examples |
|----------|-------------|----------|
| `setup_gap` | Admin UI action (`connect` / `setup` / `import`) | Service needs OAuth, token expired, required `oauth_scopes` missing, or an active shared OAuth connection has an unconfigured sibling service |
| `capture_gap` | Admin UI action (`connect` / `import` / `sync` / `review`) | Stale or missing copy freshness, empty configured local import store, or active mail ingest source with zero archived messages |
| `grant_gap` | Admin UI action (`grants`) | Captured kind whose agent data grant is `none`, or recent denied agent access attempts in the last 24 hours |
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
  privacy scrubbing), beside `internal/shared/ownership.go`.
- **Local store** lives in `internal/core/coverage/store.go`, persisted as
  `<data-dir>/coverage.json` (`0600`, atomic write, empty path disables
  persistence, fail-open on read). Per-kind confirmations stay in
  `ownership.json` (`internal/core/ownership/store.go`).

---

## Daily activity summary and coverage check-in

Before asking the operator whether anything was missed, Aegis builds a concise
**daily activity summary** (`DailyActivitySummary`, also available at
`GET /v1/admin/coverage/activity?window=24h`) from recently modified data
across registered library kinds, local import stores, the local mail archive,
the copy ledger, sync operations, and sync tombstones:

- **Active creation prioritized ahead of passive activity.** Each library kind
  declares its `ActivityClass` (`active_creation`, `correspondence`, or
  `passive`) and `ActivityLabel` beside its model in `internal/kinds` (and
  optional `activity_class` on user-defined kind schemas). Newly added or
  updated creations (such as new photos, documents, calendar entries, playlists,
  contacts, or sent messages/posts) are listed first and prominently, while
  passively generated streams (such as locations visited, tracks played or
  saved, transactions, or received-only correspondence) are grouped into a
  compact, expandable secondary section.
- **Concise and expandable.** The summary leads with a plain-English headline,
  followed by concise active-creation rows with expandable recent item hints
  and a collapsible passive activity section.
- **Known gaps.** The summary highlights sources that may be missing changes
  (expired logins, sources that timed out or could not be checked, empty import
  stores, captured kinds whose agent data grant is off, and kinds with no source
  capturing data yet) with direct action controls.
- **Summary check-in vs. library completeness.** Confirming that nothing was
  missed in today's summary (`summary_accurate: true`) records the daily
  check-in without falsely confirming empty library kinds in `ownership.json`.
  Confirming overall library completeness (`complete: true` or `confirm_kinds`)
  continues to update `ownership.json` directly so the Library tab's *"I have
  all my …"* switches stay in sync.

A **coverage check-in** captures the operator's response to whether the daily
summary or library missed anything (`POST /v1/admin/coverage/checkin`):

- **Shared confirmation with data ownership.** Passing `complete: true` (or an
  affirmative response such as *"Yes, Aegis captured all my data"*) confirms
  the library kinds directly in `ownership.json` while preserving existing user
  notes; passing `confirm_kinds` confirms specific kinds in `ownership.json`.
- **Structured missing-data entries & deterministic local parser (default).**
  The admin check-in wizard submits structured `missing_items` (data kind,
  source name, access method, and optional details) which resolve directly
  against declared library kinds, connector catalog rows, local import store
  specs, mail sources, and neutral personal-data domains — requiring no external
  LLM calls and sending no user text off the instance. Free-text `response`
  input remains supported and runs through the same deterministic local parser
  (with the optional `CoverageParser` seam for custom deployments).
- **Pluggable `CoverageParser` seam.** Callers or future opt-in deployments
  may inject a custom parser (for example an operator-enabled local/tailnet
  model); parser failures fail open to the deterministic local parser.
- **No dropped mentions.** Recognized already-supported services and bare kinds
  become immediate capture actions (`capture_now`, reusing Data Ownership's
  declared `OwnershipAction`), unsupported kinds on connected services and
  unrepresented domains become scrubbed `code_opportunities`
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

## Admin UI (Overview, Check-in Wizard, and Library)

The admin UI renders data coverage generically from `/v1/admin/coverage` and
`/v1/admin/ownership` declarations — never from hardcoded provider names or
built-in kind branches:

- **Overview (`/`) data coverage prompt.** Below the summary cards and unified
  **Needs your attention** list on Overview, the **Data coverage** prompt
  summarizes capturing and confirmed library kinds, items ready to connect or
  import, noted missing items, and the last **coverage check-in** date. The
  **"Did Aegis capture all your data today?"** button displays a subtle reminder
  badge whenever unconfirmed kinds, actionable setup items, or overdue check-ins
  exist.
- **Coverage check-in modal wizard.** Activating **"Did Aegis capture all your
  data today?"** (or clicking **"Report missing data"** in Library's Sources &
  completeness section or clicking a kind/service node in Overview's Data flow
  map) opens a focused modal wizard (`#coverage-wizard`) with a fixed header,
  fixed step rail, scrollable body, and fixed action footer:
  1. **Today's summary** — displays the concise **daily activity summary**
     (prioritizing active creation ahead of passive streams, with expandable
     recent item details and a window selector for 24h / 48h / 7d) plus **known
     gaps** with direct action buttons, then asks *"Did this summary miss anything
     you did or created?"*. The fixed footer offers **"No, nothing was missed"**
     (records a `summary_accurate: true` daily check-in without altering library
     completeness) or **"Yes, something is missing →"** to advance to Step 2. An
     expandable **Library completeness & setup** section below retains per-kind
     *"I have all my …"* switches backed directly by `ownership.json`,
     **"Yes, Aegis captured all my data"**, and setup/import/agent-access items
     ready to act on now.
  2. **What is missing** — structured requirements gathering that works
     deterministically without requiring an LLM to parse free-form text. Each
     missing data entry asks for: **what kind of data is missing** (selected
     from declared library kinds and neutral domains, or *"Something else…"*),
     **where this data is found** (app, service, website, device, or folder),
     **how this data can be accessed or exported** (selected from declared
     `access_methods`: online API/login, export file or backup download, local
     files or folder, standard protocol, manual app export, or other), and
     optional helpful details. Multiple items can be added in one check-in.
  3. **Summary** — plain-English outcomes rendered immediately in two groups:
     - **Ready to capture now** — direct action controls wired generically from
       declared `OwnershipAction` values (`connect`, `setup`, `import`, `sync`,
       `grants`, `confirm`, and `review`) for services or library kinds Aegis
       already supports.
     - **Noted for future Aegis support** — clean, plain-English confirmation of
       missing data recorded for future support (with remove/dismiss control).
- **Data flow map SVG cues.** Library kind rows in Overview's collapsible **Data
  flow map** reflect capturing, empty, grant-off, and confirmed states, and
  service nodes display compact gap badges (auth, missing scopes, empty capture,
  and unsupported counts) derived purely from `/v1/admin/coverage`. Clicking a
  kind row or service node opens the check-in wizard focused on that item.
- **Library cues & live confirmation sync.** Under **Library → Browse data**,
  the collapsible **Sources & completeness** section displays kind-level
  capture, setup, grant, and field gaps alongside a **"Report missing data"**
  shortcut opening the check-in wizard directly on Step 2 pre-selected with
  that kind. Per-kind *"I have all my …"* switches on Library and kind
  confirmations inside the coverage check-in wizard share the exact same
  `ownership.json` state, so toggling either immediately updates the other.
- **Advanced → Data coverage maintenance.** Maintainer tools — reviewing
  queued/noted coverage gaps (**Approve & queue work**, **Copy issue brief**,
  **Dismiss**) and capturing a redacted bundle via
  `POST /v1/admin/maintenance/coverage` — live in a dedicated **Data coverage**
  section under Advanced (`#section-coverage`) so the user check-in wizard
  stays focused on gathering requirements rather than project administration.

---

## Admin API routes

All routes require admin authentication on the in-tailnet admin listener and
are excluded from the published API listener allowlist (mutating routes are
CSRF-guarded):

| Route | Method | Purpose |
|-------|--------|---------|
| `/v1/admin/coverage` | `GET` | Live `CoverageAssessment` embedding `[]OwnershipStatus` for every kind, services, classified gaps, declared domains, access-method options, and the cached/local `activity` daily summary |
| `/v1/admin/coverage/activity` | `GET` | Compute (or return cached) `DailyActivitySummary` for `?window=12h\|24h\|48h\|72h\|7d` (optional `&refresh=1` forces live refresh; `&live=0` skips upstream calls) |
| `/v1/admin/coverage/checkin` | `POST` | Submit a coverage check-in (`complete`, `summary_accurate`, `missing_items`, `want_gap_ids`, `dismiss_gap_ids`, `confirm_kinds`), resolve structured missing items and/or parse free text locally, and return capture actions plus scrubbed code opportunities |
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
- **A parallel per-kind completeness or confirmation store.** Data ownership
  (`ownership.json`, `OwnershipStatus`) remains the single owner of per-kind
  completeness and *"I have all my …"* confirmation.
- **GitHub credentials or `exec` inside Aegis.** Issue filing and automated
  fix loops run outside the application in `cmd/aegis-dashboard` using the
  operator's `gh` CLI authentication, matching [`sync-maintenance.md`](sync-maintenance.md).
- **Auto-ticketing operator setup gaps.** Missing logins, empty import stores,
  and disabled grants stay as admin UI calls to action rather than GitHub
  issues.
- **Blocking agent reads.** Coverage assessment is strictly fail-open and
  never gates `/me/*` reads.
