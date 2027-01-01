# Changelog

History and design decisions for Aegis. User-facing docs do not cite GitHub
issue numbers; this file is where that context lives.

## Unreleased

### Changed

- **Daily-use admin UI restructure (`internal/admin/web/admin.html`, `internal/admin/admin.go`, `internal/core/routes.go`, `internal/core/auth.go`).**
  Replaced the six overlapping admin tabs with four daily-use sections plus a quiet **Advanced** utility link, eliminating duplicated views and surfacing actionable state first:
  - **Overview (`/`, `/home`)** is reached directly by clicking the **Aegis** icon/name in the header navigation (replacing the separate "Overview" nav entry) and leads with three clickable summary cards (Connections, Library coverage, Last 24h sync), a single deduplicated **Needs your attention** list (expired/unconnected OAuth, onboarders needing setup, sync conflicts/failures/paused queue, pending cleanups, operator coverage gaps, and Aperture hook issues), the **Data coverage** check-in prompt, **Recent agent access** (`5m`/`1h`/`24h`), **Sync & external changes**, and a collapsible **Data flow map**.
  - **Library (`/library`, `/sources`, `/imports`)** splits into **Browse data** (populated kinds first with item counts, dedicated cards for all built-in kinds including `transactions`, `documents`, `places`, and user-defined kinds, corrected `/me/{kind}` reference, contextual single alert bar with direct Connect/Reconnect/Set up action, and collapsible **Sources & completeness**) and **Sources & imports** (`/sources`, consolidating connected library sources, local mail archive, Google Takeout, declared local import stores, and user-defined kind file selection).
  - **Connections (`/connections`, `/services`)** combines **Connected services** (honest status badges based on presence/onboarder/sample flags rather than `No OAuth`, sorted needs-attention first, with connector-declared onboarding rendered inline in per-service drawers) and **Data grants** (`/connections?view=grants`, plain-English narrowed-disclosure labels, and optional disclosure of read-only service/app/pipeline accessors hidden behind a single toggle).
  - **Maintenance (`/maintenance`, `/hygiene`, `/sync`)** unifies **Data hygiene** (cleanup opportunities first; rule/schedule configuration folded below) and **Sync & changes** (single home for sync conflicts, active sync tombstones, sync activity, live queue, schedules, and copy freshness) under one attention badge.
  - **Advanced (`/advanced`)** narrows to Aperture & hook health, Runtime & Cache, Data coverage maintenance, and collapsible Copy ledger, removing duplicate sync tables and buried import panels.
  - Added durable admin-only SPA routes `/connections`, `/sources`, `/imports`, and `/maintenance` (alongside existing aliases, excluded from the published API listener allowlist) and a minimal unauthenticated browser sign-in screen (`internal/admin/web/admin_login.html`, served as 401 `text/html` only when `Accept` contains `text/html` on admin shell paths) so unauthenticated browser visits verify the admin key inline without advertising admin API routes.

### Fixed

- **Connector onboarding rendering and library preview bugs in `admin.html`.**
  Fixed `shared.OnboardingSpec` / `OnboardingStatus` / `ProbeResult` deserialization in `internal/admin/web/admin.html` to read PascalCase JSON fields (`Title`, `Description`, `Fields`, `Steps`, `Checks`, `State`, `Hints`, etc.) emitted by Go structs in `internal/shared/onboarding.go`, so inline Immich and YNAB setup drawers and the stepped walkthrough modal populate cleanly instead of rendering blank panels. Added honest presence fields (`static_credential_label`, `has_onboarder`, `is_sample`) on `AdminService` (`GET /v1/admin/summary`) so non-OAuth and sample services report accurate status badges. Fixed dedicated item renderers for `transactions`, `documents`, `places`, and user-defined kinds in Library previews, corrected the displayed agent path from `/v1/admin/library/{kind}` to `/me/{kind}`, and fixed `ok · undefined` source counts and hidden empty copy-status filters.

- **Sync activity and data hygiene polish (issues #437, #443).** Recorded
  durable read-only `local_import` sync operations when operators run
  synchronous local-import-store imports (`POST /v1/admin/{store}/import` for
  Quicken, Timeline, Signal, and LinkedIn) via a provider-free
  `ImportOperationReporter` seam in `internal/connectors` and
  `shared.LocalImportOperationResult`. Added `-sync-op-retention-days` /
  `AEGIS_SYNC_OP_RETENTION_DAYS` to configure sync operation log retention at
  startup. Fixed minor admin UI bugs on `/sync` (prevented `7d`/`30d` or
  filtered views from overwriting the 24h Home strip and nav failure badge,
  removed duplicate `dry run` badges in the operations table, and expanded
  live queue progress formatting for converge, mirror, and hygiene jobs).
  Preserved `service`, `check_id`, `kind`, and `dry_run` metadata on early
  terminal error steps in `hygieneApplyRunner.Run`, rejected `hygiene_apply`
  in `ScheduleStore.Upsert`, distinguished dry-run approval audit actions
  (`hygiene.opportunity.dry_run`) from live approvals (`hygiene.opportunity.approve`),
  and updated `AGENTS.md` to include Phase 5 contact hygiene files and issue #437.

### Added

- **Daily activity summary in the data coverage check-in prompt.**
  Added a concise, prioritized daily activity summary (`DailyActivitySummary`, `GET /v1/admin/coverage/activity?window=24h`, embedded cached/local `activity` on `GET /v1/admin/coverage`, and `summary_accurate` daily check-ins on `POST /v1/admin/coverage/checkin`). Each library kind declares its `ActivityClass` (`active_creation`, `correspondence`, or `passive`) and `ActivityLabel` beside its model in `internal/kinds`, implements a kind-owned `RecentActivityExtractor`, and local import stores implement `connectors.RecentActivityProvider` (`internal/admin/coverage_activity.go` stays provider-free and built-in-kind-free). Active creation changes (such as newly added photos, documents, calendar entries, playlists, contacts, user-defined items, and sent correspondence) are prioritized ahead of passive streams (such as locations visited, tracks played or saved, transactions, and received-only mail), with expandable recent item hints, a compact collapsible passive section, and an inline **Known gaps** indicator. Updated Step 1 of the coverage check-in wizard (`internal/admin/web/admin.html`) to lead with the daily summary and ask *"Did this summary miss anything you did or created?"*, offering **"No, nothing was missed"** (`summary_accurate: true`, leaving `ownership.json` completeness switches untouched) and **"Yes, something is missing →"**, while keeping library completeness switches and **"Yes, Aegis captured all my data"** available in an expandable section below.

- **Data coverage check-in modal wizard and structured missing-data requirements gathering.**
  Redesigned the admin UI coverage check-in flow (`internal/admin/web/admin.html`) to feel like simple user requirements gathering rather than project administration. Replaced the inline Home check-in drawer with a full-screen, 3-step modal wizard (`#coverage-wizard`) featuring a fixed header, fixed step rail (`1 · Your data` → `2 · What is missing` → `3 · Summary`), scrollable body, and fixed footer action buttons. Moved maintainer tools (`Approve & queue work`, `Copy issue brief`, `Capture coverage bundle`) out of the user wizard into a dedicated **Data coverage** maintenance section under **Advanced** (`#section-coverage`), and simplified the Home coverage strip and Library kind cues. Added structured `missing_items` support (`shared.CoverageMissingItem`, declared `domains` and `access_methods` options on `CoverageAssessment`, and deterministic `resolveStructuredMissingItem` in `internal/admin/coverage_parse.go`) so the wizard asks what kind of data is missing, where it is found, and how it can be accessed or exported without relying on an LLM to parse free-form text. Also updated `loadLibrary` on 403/404 so sources, completeness switches, and **"Report missing data"** stay visible when a kind's agent data grant is off.

- **Data coverage Phase 2: Overview Map call to action and missing-data UI cues (issues #444, #454).**
  Added the admin UI surface for **data coverage** in `internal/admin/web/admin.html` using strictly declaration-driven rendering from `/v1/admin/coverage` and `/v1/admin/ownership` (enforced by `TestAdminHTML_RestatesNoCoverageCopy` in `internal/core/docs_hygiene_test.go`). On Home (`/`), added a **Data coverage** posture strip alongside `#home-sync-strip` summarizing capturing, empty, and confirmed library kinds, setup actions, code gaps, and last check-in date, plus a **"Did Aegis capture all your data today?"** call-to-action button with a subtle reminder badge when unconfirmed kinds, unaddressed gaps, or overdue check-ins exist. Added an inline **coverage check-in** drawer on Home displaying detected coverage gaps with *"I want this"* / *"Not relevant to me"* toggles, one-click **"Yes, Aegis captured all my data"** (writing directly to `ownership.json`), and a free-text **"No, some data is missing"** input calling `POST /v1/admin/coverage/checkin`, rendering parsed responses immediately into **Ready to capture now** (wired generically from declared `OwnershipAction` kinds `connect`, `setup`, `import`, `sync`, `grants`, and `confirm`) and **Needs Aegis support (code work)** (scrubbed work proposals with **Approve & queue work**, **Copy issue brief**, **Dismiss**, and **Capture coverage bundle** calling `POST /v1/admin/maintenance/coverage`). Updated `renderFlowMap` so library kind rows reflect capturing, empty, grant-off, and confirmed states and service nodes display compact auth/scopes/capture/unsupported gap badges derived purely from `/v1/admin/coverage`. Enhanced `renderOwnershipIntoSources` on the Library tab with kind-level capture/setup/grant/field gaps and a **"Report missing data"** shortcut opening the Home check-in drawer pre-focused on that kind, keeping Library *"I have all my …"* switches and Home coverage check-ins synchronized live over the same `ownership.json` confirmation state. Fixed `LIBRARY_DATA_TYPES`, `DATA_TYPE_LABELS`, `FLOW_ICONS`, and `libraryDataByKind` in `admin.html` to include `documents`. Added end-to-end coverage UI and ownership-sync tests in `internal/core/coverage_test.go` and updated `docs/data-coverage.md`, `docs/data-ownership.md`, `docs/api.md`, and `docs/audience-map.md`.

- **Data coverage seam vocabulary, declaration enrichment, assessment engine, and admin API (issues #444, #453).**
  Introduced **data coverage** (`internal/shared/coverage.go`, `docs/data-coverage.md`, `docs/glossary.md`) built directly on **data ownership** (`OwnershipStatus` and `ownership.json`) so both answer the user's *"where is my data?"* question toward *"put my data in Aegis"* without duplicating per-kind completeness or confirmation state. Enriched `OwnershipStatus` (`internal/shared/ownership.go`, `internal/admin/ownership.go`) with live `agent_access`, `grant_disabled`, `source_issues`, and honest expired-token / missing-scope status, and embedded `[]OwnershipStatus` directly on `CoverageAssessment.Kinds`; coverage check-in confirmations (`complete: true` or `confirm_kinds`) write directly to `ownership.json`. Added kind-owned `DiscoveryAliases` on `LibraryKind` (`internal/kinds`) and `UserDefinedKindSchema` so operator coverage check-ins parse without switching on built-in kind IDs in `core`. Enriched `ConnectionMaturity` and `KindMaturity` (`internal/connectors/maturity.go`, `maturity_catalog.go`) with shared OAuth connection families (`Connection`), work-item metadata (`LibraryKind`, `WorkKind`, `WorkHint`, `SkipCoverage`), and missing `imap-mail` and `pop3-mail` protocol-mail maturity rows. Added durable local check-in and gap-preference storage in `internal/core/coverage` (`<data-dir>/coverage.json`, `0600`, atomic write, fail-open on read) plus redacted maintenance bundle writing (`<data-dir>/maintenance/coverage-<UTC>.json`, `0600`, scrubbing emails, tokens, and local filesystem paths while keeping raw operator prose strictly local). Added `AccessMetrics.DeniedLibraryCounts` (`internal/core/metrics/access.go`), `Server.MissingOAuthScopes` (`internal/core/admin_host.go`), and strictly admin-gated `/v1/admin/coverage*` and `/v1/admin/maintenance/coverage` routes (`internal/admin/coverage.go`, `coverage_parse.go`, `coverage_admin.go`, `internal/core/routes.go`, excluded from the published API listener allowlist in `internal/core/listener.go`).

- **Photo identity ladder, sync convergence, and Immich write/delete surface (issue #376).**
  Established a kind-owned, rule-extensible **photo identity** ladder in
  `internal/kinds` (`PhotoIdentity`, `PhotoHash`, `PhotoMatchPolicy`,
  `PhotoMatchRule`, `PhotoMatchLadder`, `PhotoMatcher`, `PhotosMatch`,
  `PhotoMatchKey`, `PhotoItemKey`, and within-service duplicate grouping via
  `FindDuplicatePhotos` / `SelectCanonicalPhoto`) so content-hash matches
  (`match=content_hash`) and asymmetric capture-metadata fallbacks
  (`match=taken_at_dimensions`, guarded by camera make/model when both sides
  declare one) merge order-independently while distinct compatible hashes never
  merge and future hygiene/cleanup identification methods (perceptual hashes,
  provider duplicate cluster IDs, custom rules) plug in without changing callers.
  Added `EntityID` and `Match` fields to the neutral `Photo` model, declared
  `photos` as a ready sync participant (`SyncParticipant: true`,
  `SyncIdentity.Ready: true`) in `BuiltinLibraryKinds`, and added typed photo
  write/delete/paging/metadata/trash-restore provider seams
  (`PhotoWriteProvider`, `PhotoDeleteProvider`, `PhotoPageProvider`,
  `PhotoMetaProvider`, `PhotoTrashRestoreProvider`) plus the kind-owned
  `photosConvergePlan` (ephemeral in-memory byte transfer — Aegis still never
  stores media — dry-run classification, member-extras conflict adoption, and
  `DeleteOps` with metadata-only tombstone snapshots) in `internal/kinds`.
  Implemented the write, bulk-upload-check, soft-delete to trash, trash restore,
  cursor-paging, and metadata lookup surface on `ImmichConnector` (enriching
  Immich EXIF camera make/model, byte size, `updatedAt` etag, and `sha1:`
  `entity_id`), keeping `GooglePhotosConnector` (Picker API) and
  `BlueskyConnector` (`POST /me/photos/share`) read-only for sync convergence.
  Added `photoChecker` and checker chaining in `internal/syncjobs/freshness.go`,
  registered `photos` in `SyncFreshnessKinds`, added glossary entries for
  **photo identity** and **photo write surface**, and updated
  `docs/sync-identity.md`, `docs/sync-delete-propagation.md`, `docs/api.md`,
  `docs/configuration.md`, and `docs/connect/immich.md`.

- **Sync delete propagation via tombstones (issue #369).** Added durable **sync
  tombstones** (`sync_tombstones` SQLite table co-located with `sync_jobs` /
  `copy_ledger.db`, default 30-day recovery window configurable via
  `-sync-tombstone-retention-days` / `AEGIS_SYNC_TOMBSTONE_RETENTION_DAYS`)
  with bounded neutral recovery snapshots so affirmative hub deletions survive
  the delete they record and can be undone within the retention window.
  Added `deleted` copy status (`copies.CopyStatusDeleted`, never deleting copy
  ledger rows) to separate deleted-on-purpose copies from unexplained `missing`
  copies in freshness checks and rollups. Declared per-kind delete semantics
  (`DeleteOps` on `ConvergePlan` in `internal/kinds`, provider delete interfaces
  across Google Contacts/Calendar, Microsoft Contacts/Calendar, CardDAV/CalDAV,
  Spotify, YouTube Music, and Apple Music): playlists support both `entity`
  (remove playlist) and `empty` (clear synced tracks) modes with rename/extras/order
  divergence guards, contacts and events enforce `If-Match` etag guards, and
  liked tracks / saved albums / followed artists support `unsave` strictly
  scoped to synced items on replicas that support unlike/unsave/unfollow.
  Added per-relationship `delete_policy` (`manual` default, `propagate` opt-in)
  and optional `delete_mode`, kind-agnostic `delete_propagate` sync runner with
  dry-run and per-target `delete` sync operations, manual conflict path for
  diverged copies (`ConflictFieldDelete`) plus adopting member `missing`
  conflicts onto the hub via tombstones, recovery via snapshot or surviving
  member (`RestoreTombstone`), strictly admin-only `/v1/admin/sync/tombstones*`
  routes (404 on the published API listener), Library and Sync tab admin UI
  panels, glossary entries, and design note (`docs/sync-delete-propagation.md`).

- **Sync activity log and summaries (issue #443).** Added a durable, append-only
  `sync_operations` table co-located in the sync SQLite database
  (`copy_ledger.db` / `sync_jobs.db`, fail-open on write, 30-day default
  retention pruned during worker housekeeping) so recorded **sync operations**
  survive queue re-enqueues and 7-day `sync_jobs` pruning. Standardized a
  provider-free upstream-effect vocabulary (`read`, `write`, `delete`,
  `write_delete`) and bounded mutation counters (`examined`, `created`, `updated`,
  `deleted`, `skipped`, `failed`, `merged`, `renamed`) in `internal/shared`
  (`sync.go`, `hygiene.go`) and declared hygiene connectors (`ynab_hygiene.go`,
  `contacts_hygiene.go`, `google_hygiene.go`, `microsoft_hygiene.go`,
  `carddav_hygiene.go`). Wired operation recording across `SyncWorker`
  completion/failure/cancel hooks, per-target fan-out inside `convergeRunner`
  (eliminating blank-service rows for multi-target converge), `hygiene_check`
  (`read`), `hygiene_apply` (dry runs and already-applied no-ops as `read`, live
  applies as `delete` / `write` / `write_delete`), `mirror`/`repair`, mail ingest,
  `freshness_check`, `canary`, and conflict resolution (`ResolveConflict` with
  `conflict_accept` / `conflict_reject`). Exposed strictly admin-only,
  in-tailnet APIs `GET /v1/admin/sync/operations` (filtering by service, library
  kind, job type, effect, outcome, time window / `since` / `until`, and
  pagination with generic facets) and `GET /v1/admin/sync/summary` (`24h` /
  `7d` / `30d` / `all` totals, queue brief, breakdowns by service, library kind,
  and job type, and recent external mutations), excluded from the published API
  listener allowlist. Promoted sync activity to a durable admin UI route `/sync`
  (top navigation tab with subtle recent-failure badge, summary KPI cards and
  breakdowns, multi-axis filterable operations table, live queue controls,
  recurring schedules, and copy freshness) while keeping `/advanced#section-sync`
  working, and added a compact **Sync & external changes** strip on **Home** (`/`)
  and a **Recent hygiene operations** feed on **Data hygiene** (`/hygiene`) with
  cross-links into `/sync`. Added **Sync operation** and **Sync activity** to
  `docs/glossary.md` and updated `docs/api.md`, `docs/configuration.md`,
  `docs/observability.md`, and `docs/data-hygiene.md`.

- **Contacts deduplication hygiene checks for Google Contacts, Microsoft Contacts, and CardDAV (issue #437).**
  Hygiene Phase 5 adds shared within-service contact duplicate grouping,
  confidence tiering (`high` for email/phone/handle/durable vCard UID vs `review`
  for opt-in guarded display name), canonical card selection (preferring
  populated fields, durable vCard `UID`, newest update timestamp, and cleanest
  display name), and merged contact previews (`FindDuplicateContacts`,
  `SelectCanonicalContact`, `MergeContactPreview`, `HasDurableContactUID`,
  `ContactUpdatedAt`) in `internal/kinds/contact_dedupe.go`. Added optional
  `connectors.TokenScopeHost` (`Server.TokenScopes` in `internal/core/proxy.go`)
  and strictly one-way write-implies-read scope satisfaction in
  `internal/core/connections.go`. `GoogleContactsConnector` (`google`),
  `CardDAVConnector` (`dav-contacts`), and `MicrosoftContactsConnector`
  (`microsoft-contacts`) each implement `connectors.HygieneProvider` and
  `connectors.HygieneDryRunner` declaring the `duplicate-contacts` check for
  kind `contacts` (`CanApply: true`, `SupportsCanonicalRename: true`) with the
  shared rule fields `match_emails` (default `true`), `match_phones` (default
  `true`), `match_handles` (default `true`), `match_names` (default `false`),
  and `require_organization_on_name` (default `true`). All three checks operate
  strictly on their own single-service `ListUserContacts` list, compute a
  merged contact preview before approval, protect writes with etags
  (`UpdateGoogleContact` etag-guarded `PATCH` + `DeleteGoogleContact` /
  `BatchDeleteGoogleContacts` in `google_write.go`; `PutContact` + `DeleteContact`
  with `If-Match` etag in `dav.go`/`carddav.go`; `UpdateMicrosoftContact` +
  `DeleteMicrosoftContact` with `@odata.etag` in `microsoft-mirror.go`), handle
  upstream 404 idempotently, abort cleanly on remote etag conflicts, and fail
  apply terminally with actionable scope/credential guidance on read-only
  Google (`contacts.readonly`), Microsoft (`Contacts.Read`), or CardDAV
  credentials while keeping detection and `/me/contacts` reads unaffected and
  read-only. Added connector `httptest` mock tests, `syncjobs` runner cache
  invalidation tests, and hub end-to-end tests verifying `contacts` cache
  invalidation and redacted audit logging. Updated `docs/data-hygiene.md`,
  `docs/connect/google-contacts.md`, `docs/connect/microsoft-contacts.md`,
  `docs/connect/caldav-carddav.md`, and `docs/glossary.md`.

- **Custom canonical display name controls in the data-hygiene admin UI.** When a
  hygiene check declares `supports_canonical_rename: true` on apply-capable
  cleanup opportunities, the admin UI (`internal/admin/web/admin.html`) lets
  operators edit the surviving item's canonical display name inline on the card
  or inside the **Approve** confirmation box, with live rename preview, **Reset**,
  blank/length validation, **Dry run** validation using the edited name, and
  batch approval support (`canonical_names` on `POST /v1/admin/hygiene/opportunities/approve`).

- **YNAB duplicate-payee hygiene check (issue #436).** Hygiene Phase 4 adds
  YNAB payee listing (`ListPayees`, `ListUserPayees`, with `/plans/{plan_id}`
  to `/budgets/{budget_id}` fallback and optional pagination) and `payee_id` /
  `category_id` enrichment in `Extra` / `Sources[].Extra` without altering the
  neutral `Transaction` wire shape or `/me/transactions/items` redaction
  (`internal/connectors/ynab.go`). `YNABConnector` now implements
  `connectors.HygieneProvider` and `connectors.HygieneDryRunner` in
  `internal/connectors/ynab_hygiene.go`, declaring the `duplicate-payees`
  check for kind `transactions` (`CanApply: true`) with configurable
  `strip_bank_prefixes` (default `true`), `min_similarity` (default `85`),
  `min_transactions` (default `1`), and `ignore_payees` rules. Detection
  clusters duplicate payees within each configured YNAB plan using shared
  `internal/kinds` normalization/similarity helpers, proposes a default
  canonical payee (most transactions, breaking ties by cleanest/shortest
  display name), emits `app.ynab.com` links and transaction counts, and
  excludes deleted, transfer (`transfer_account_id` / `Transfer : …`), and
  system (`Starting Balance`, `Manual Balance Adjustment`) payees. Approved
  applies verify live payee metadata, consolidate duplicates via YNAB's native
  `DELETE /plans/{plan_id}/payees/{dup_id}?replacement_payee_id={canonical_id}`
  (with `/budgets/{budget_id}` fallback and optional canonical display-name
  rename via `PATCH .../payees/{canonical_id}`, also supported through optional
  `canonical_name` on `POST /v1/admin/hygiene/opportunities/{id}/approve`),
  handle 404 idempotently, surface 429 `Retry-After` backoff with resumable
  partial progress cursors, and fail cleanly as terminal on read-only write
  tokens while keeping `/me/transactions` and `/v1/services/ynab/*` strictly
  read-only. Updated `docs/connect/ynab.md`, `docs/data-hygiene.md`,
  `docs/glossary.md`, and `docs/api.md`.

- **Data hygiene admin UI (issue #435).** Hygiene Phase 3 adds the
  declaration-driven **Data hygiene** surface to the admin SPA
  (`internal/admin/web/admin.html`) at the durable admin-only route `/hygiene`
  (wired into `TAB_ROUTES`, `FLOW_TABS`, `adminShellPaths`, and
  `registerAdminRoutes`, excluded from the published API listener allowlist).
  Operators can view connector-declared **hygiene checks** grouped by service,
  render and edit typed rule inputs (`bool`, `int`, `string`, `string[]`)
  generically from `/v1/admin/hygiene/checks`, configure schedule cadence, run
  checks on demand with live status polling, and review **cleanup
  opportunities** filtered by service, library kind, and status — with inline
  confirmation before upstream **Approve** (echoing reviewed revisions),
  **Dry run** preview, read-only connector guidance with upstream deep links,
  and multi-select batch approve/dismiss. Subtle pending-count badges on the
  Library tab, Data hygiene tab, and per-kind Library chips appear only when
  pending cleanup opportunities exist, keeping clean or disabled instances
  uncluttered. `GET /v1/admin/hygiene/checks` and
  `GET /v1/admin/hygiene/opportunities` enrich responses backward-compatibly
  with declared check metadata, service/kind display labels, schedule/job
  state, and orphan-applying reconciliation. Added
  `TestAdminHTML_RestatesNoHygieneCopy` plus admin UI and published-listener
  isolation tests; updated `docs/audience-map.md`, `docs/api.md`,
  `docs/data-hygiene.md`, and `docs/external-access.md`.

- **Data hygiene sync runners, scheduling, cache invalidation, and audit (issue #434).**
  Hygiene Phase 2 wires connector-declared hygiene checks and admin-approved
  cleanup opportunities into the durable `internal/syncjobs` queue:
  `hygiene_check` and `hygiene_apply` job types and kind-agnostic, provider-free
  runners (`internal/syncjobs/hygiene_runner.go`) with `Retry-After` pacing
  (`SyncRetryAfter` and `shared.HygieneRetryAfter`), bounded multi-step apply
  chaining that resumes across restarts, `dry_run: true` validation (including
  optional `connectors.HygieneDryRunner`), idempotent already-applied handling,
  and automatic participation in pause, rollups, cancellation, and Prometheus
  sync metrics. Enabling a check with `every_seconds > 0` arms a recurring
  `hygiene_check` schedule in `sync_schedules` (disarmed on disable or
  `every_seconds = 0`; defaults stay disabled). Admin routes (`/run`, single and
  batch `/approve`, `/dismiss`) queue work without blocking HTTP lifetimes,
  return `503` when the sync queue is disabled, invalidate affected library kind
  and service caches on real apply completion (`InvalidateLibraryKind` /
  `InvalidateService`), and write redacted `admin` and `sync` durable audit
  events. Updated `docs/data-hygiene.md`, `docs/observability.md`, and
  `docs/api.md`.

- **Sync maintenance loop on rails (issue #243).** The loop's last manual
  halves are now scheduled — outside the application, like the rest of the
  maintenance tooling. `aegis-dashboard canary` is a synthetic regression
  canary: it drives the connector functionality against the mock connector
  (the drift-injection harness's saved-tracks shapes — healthy pages must
  parse to the fixture's tracks, learned renames must keep working, shape
  drift must be flagged, garbage must error) and files a `sync-failure`
  ticket through the tool's ticket surface when the behavior regresses. It
  runs three times a day on GitHub Actions
  (`.github/workflows/maintenance.yml`) — the instance-free halves of the
  loop tick there, with capture and scan staying on the instance — and
  never touches a live Aegis instance, a live provider, or credentials.
  Ticket intake is
  the pickup side: `aegis-dashboard intake` lists open `sync-failure`/`ready`
  tickets whose repro bundle is attached as fix-cycle work orders, oldest
  first, with the fixture/repro-test paths and expected/actual shape a fix
  PR turns green; ready-labeled tickets missing half the bundle are
  reported as incomplete rather than dropped. A scheduled driver consumes
  the queue and starts fix cycles without a human initiating each one.
  Out of scope here: canary tier escalation (anonymous → read-only live
  accounts — the in-app `canary` job type stays the vehicle for those and
  for manual drills).

- **Apple Music (issue #144).** An `apple-music` connector over the MusicKit
  API — library playlists, tracks (liked/saved), albums, and artists into
  `/v1/library/*`, playlist contents behind content transport, and full
  mirror participation in both directions (playlist + liked-track placement,
  copy-ledger stamps). Placement matches **ISRC-first** (`filter[isrc]`
  catalog lookup, then a duration-guarded name search), and Apple-sourced
  library songs batch-resolve their catalog ids to ISRCs so the other side
  matches durably instead of by name. Apple Music is not OAuth: Aegis signs
  the developer token itself (ES256 from the operator's MusicKit key) and
  sends the user's Music User Token beside it — both stored as static
  service credentials through the generic setup flow (never agent-visible).
  An Apple Developer Program membership is required to self-host. Liked
  tracks map to the library both ways (favorites are writable but not
  enumerable, so they cannot support read-your-write mirroring). Guide at
  `docs/connect/apple-music.md`. Out of scope: artist follow writes (Apple
  Music has no follow graph), catalog search as agent API, and an in-page
  MusicKit JS authorize button (the setup guide carries a copyable snippet
  instead).

- **Microsoft 365 / Outlook mail (issue #399).** A `microsoft-mail` Graph
  connector — `GET /me/messages` — serving neutral messages that merge with
  Gmail and the mail archive on RFC Message-ID (`internetMessageId`), with
  mailbox/direction mapped from the folder list and full bodies behind
  content transport (`/v1/services/microsoft-mail/messages/{id}`). It is
  also the third local-mail-archive ingest beside Gmail live paging and the
  Google Takeout walk: bounded batches over the mailbox with a durable
  continuation cursor (Graph's `@odata.nextLink` query), fail-open per
  message, and throttling (429) surfaced as ingest back-off that honors
  `Retry-After`. One top-level `microsoft` connection again (PKCE +
  `offline_access`), surface scope `Mail.Read`; tenant admin-consent
  failures stay fail-open. Guide at `docs/connect/microsoft-mail.md`; Entra
  app registration in the README setup section. Out of scope: sending,
  attachments as documents, and Graph `/delta` incremental ingest.

- **Takeout mail attachments are now documents (issue #215).** The mail
  import parses MIME attachment summaries at ingest (they ride
  `sources[].extra.attachments` in the same wire shape live Gmail already
  used) and the archive persists them on the row. Attachments of read-only
  export sources surface in `GET /v1/library/documents` as
  `email-attachment` documents, and their bytes are fetchable at
  `GET /v1/library/documents/{service}/{id}/bytes` — the `blob_url` those
  copies carry — so historical mail that exists only in a Takeout export can
  contribute paperwork without paging live Gmail. Canonical (live) sources
  keep their own attachment surface; when both sides know one attachment of
  a message, the listing merges them into a single document with one source
  per copy (identity: Message-ID + filename + type + size). Rows imported
  before this change are examined lazily on first listing. Parse failures
  stay fail-open: a bad part is skipped, the message is kept.

- **Microsoft 365 / Outlook calendar and contacts (issue #145).** Two
  Graph connectors — `microsoft-calendar` (`/me/calendarView`, free/busy
  view included) and `microsoft-contacts` (`/me/contacts`) — serving
  neutral events and contacts that merge with Google sources on iCalUID /
  email / phone. One top-level `microsoft` connection with OAuth 2.0 PKCE
  (RFC 7636, `pkce: true`) and `offline_access`; surfaces gate on
  `Calendars.Read` / `Contacts.Read` (add the `ReadWrite` variants to sync
  **to** Microsoft). Both connectors also place events and contacts
  (create-or-update with `@odata.etag` If-Match conflicts), so either
  service can be a sync-group member in either direction; a cross-service
  copy is never placed under the source service's calendar id (the target
  falls back to its own default calendar). Work-tenant admin-consent
  failures stay fail-open (`unauthorized` on the surface). Guides at
  `docs/connect/microsoft-calendar.md` / `microsoft-contacts.md`, Entra
  app registration in the README setup section.
- **Free/busy projection (issue #145).** A sync relationship for `events`
  may declare `projection: "freebusy"` (`POST /v1/admin/services/{id}/sync`):
  copies placed on that member are busy blocks only — times, no title,
  description, attendees, or location — while cross-service identity
  survives so re-runs match instead of duplicating. The "keep my work
  calendar's busy blocks on my personal calendar" case.
- **Converge dry run (issue #145).** A `converge` job with
  `payload: {"dry_run": true}` classifies placement without writing: the
  job progress reports `matched` / `created` / `would_conflict` and no
  placements, copy rows, or conflict records land. The entity shapes
  (contacts, events) declare the classify hook; other shapes reject a dry
  run as terminal.
- **Graph delta reads (issue #145).** The entity converge plans read the
  provider's change feed when one exists (`ContactDeltaProvider` /
  `CalendarEventDeltaProvider`; Graph `/me/contacts/delta` and
  `/me/calendarView/delta` for Microsoft). The resume token is recorded as
  the collection copy row's watermark, so each source+member pair resumes
  where it left off; expired tokens (410) restart the feed and reported
  deletions are dropped (convergence places and never deletes).
- **PKCE connections (issue #145).** `connections{}` entries accept
  `"pkce": true` for OAuth 2.0 PKCE (S256): a code verifier rides the
  login state and is required at token exchange. An empty `client_secret`
  is omitted from token requests, so public clients work.
- **GitHub contacts (issue #289).** A hosted connector that lists
  organization members and followed users from the GitHub REST API as
  neutral `Contact` values on `/v1/library/contacts`. OAuth app auth
  (`connections.github`, `read:user` + `read:org`); tokens stay in
  Aegis's encrypted store. `login` maps to `handles: ["github:login"]`,
  `name` falls back to login, `company` becomes `organization` (falling
  back to the first org the user was seen in), and public profile email
  becomes `emails`. Profile metadata only — no avatars, repos, issues,
  or activity. The maturity catalog declares those gaps (repositories /
  issues / activity unsupported). Service id `github`, display name
  "GitHub"; connection guide at `docs/connect/github.md`.

### Changed

- **Legacy token files rekey at load.** A `tokens.json` carrying any shape
  the current writer no longer produces — version 1 or 2, a missing
  `key_check`, or master-key (saltless) ciphertexts — is re-sealed in the
  current format on startup: same passphrase, fresh master salt, PBKDF2
  cost at the default (never below the cost already in use). Previously
  the file only upgraded when a token happened to be written, so a
  read-only install kept its v1 layout forever and the legacy readers
  could never be retired. A file whose entries fail to decrypt is never
  rewritten, so unreadable ciphertext is never dropped; a failed rewrite
  leaves the file in place and is retried on the next start.
  `-token-new-pass` is unchanged for rotating the passphrase itself.

- **Library API base path is `/me` (issue #421).** The kind-centric surface
  moves from `/v1/library/{kind}` to `/me/{kind}` — it is the user's own
  data, so it now reads as such (`/me/tracks`, `/me/messages`,
  `/me/photos/share`, `/me/links`, …). Every route, agent instruction,
  admin-UI hint, and doc example follows; the fixed cross-kind entries
  (`links`, `review`, `copies`) and the user-defined-kind path default
  move with it. This is a clean cut with no `/v1/library` alias — old
  agent calls 404 and need the new base path. The concept vocabulary is
  unchanged: **library kind**, **unified library**, `LibraryKind`, and
  the `internal/library` package all keep their names — only the URL
  moved. Watch the prefix when matching: `/me/` (not `/me`, which would
  also swallow `/metrics`).

- **Local import store spec registry (issue #393).** Signal, Quicken,
  Timeline, and LinkedIn now register through one connectors-side
  declaration (`LocalImportStoreSpecs()`) instead of per-store wiring
  across the hub: CLI flags (`-<stem>-store` / `-import-<stem>`), data-dir
  paths, one-shot CLI import, connector registration, admin
  status/import routes, ownership evidence, permissions-overview rows,
  and the admin UI panels all iterate the registry. The hand-written
  admin.html import sections are replaced by a renderer fed from
  `GET /v1/admin/import-stores` (declared panel copy + live status) —
  the issue #265 "declare, don't render" rule for the import family —
  which also adds the previously missing Timeline import panel. Adding a
  local import store is now a store file beside its spec constructor, one
  registry line, and docs; `TestLocalImportStoreSpecs` pins the
  declaration contract. No import behavior changes.

### Removed

- **Legacy token file formats.** `tokens.json` is version 3 only: a version 1
  or 2 file, or one missing its `key_check`, is refused at startup with
  `unsupported token file version: N` rather than migrated. The readers that
  made migration possible are gone — the bare-string (v1) entry parser, the
  master-key (saltless) decrypt path, the implicit 100k PBKDF2 cost, and the
  "every entry failed to decrypt" heuristic that stood in for a key check on
  files that predate one. The key check is now required, so a wrong
  passphrase is always detected. **Upgrade path:** boot the previous release
  once — it rekeys a legacy file to the current format at load under the same
  passphrase — then deploy this one. `-token-new-pass` is unchanged for
  rotating the passphrase.

- **One-shot mirror API (`POST /v1/library/mirror`, issue #389).** The
  request-driven copy surface is gone in a clean cut: the queued `mirror` /
  `repair` jobs already carry deliberate-copy work (chained steps, one
  target playlist, durable cursor), and `converge` keeps each kind's sync
  group consistent with its canonical home — including contacts and events,
  which had no queued mirror job and now copy only through convergence.
  The route, the `HandleLibraryMirror` / `HandleEntityMirror` handlers, and
  their request/response types are deleted; the sync seam they shared
  (connector placement adapters, copy-ledger stamping, `MirrorSource` /
  `MirrorTarget`) is untouched and keeps serving the queue. Library
  instruction copy no longer points agents at the endpoint (it was
  admin-tier anyway); deliberate copies are owner-driven via the Data sync
  panel. Copy-ledger rows written by past one-shot mirrors remain valid for
  freshness and repair.

### Added

- **LinkedIn connections import (issue #218).** LinkedIn exposes no
  third-party connections API, so 1st-degree connections arrive as a local
  import store beside Signal/Quicken/Timeline: `-import-linkedin` reads the
  LinkedIn data export — the archive `.zip`, `Connections.csv` /
  `Contacts.csv`, or a directory of CSVs — into `<data-dir>/linkedin.db`,
  and the `linkedin` source feeds `/v1/library/contacts` where identity
  matching can fold connections into the same people as Google Contacts or
  CardDAV. Name → `Contact.Name`, email → `emails`, profile public id →
  `handles`, company → `organization`; the profile URL, position, and
  connection date stay on `sources[].extra`. Contact metadata only —
  profile photos and other media are never stored. Re-import skips rows
  already stored (keyed by profile public id). Admin surface: Advanced →
  LinkedIn import (`/v1/admin/linkedin/*`); maturity catalog declares the
  messaging / posts / jobs / recommendations gap as unsupported.

- **Identity-keyed copy watermarks (issue #384).** Per-item watermark rows
  key on the item's durable identity where it has one — vCard UID, email,
  iCal UID — with the display name as the fallback for items that carry
  none. A rename (or retitle) on the canonical home no longer orphans the
  row: the re-run finds it and takes the If-Match update path instead of
  placing a fresh copy under the new name. Rows written under the older
  display-name key still resolve (the lookup falls back) and are retired
  as they are re-stamped, so landing this does not re-place tracked
  copies. An accept of a record conflict keeps the hub's durable id on the
  merged write, so the rows keep keying the same card or event through
  later renames.

- **Playlist order reconciliation (issue #378).** Order is fidelity: a
  playlist reordered on its canonical home is re-ordered on its converged
  copies. The write contract is a new `PlaylistOrderProvider`
  (`SetPlaylistOrder`) — a set-preserving permutation of the playlist's
  own items, so a reorder never adds or removes anything. Spotify applies
  it as positional moves (the reorder mode of the playlist-items PUT);
  YouTube Music, which exposes no move operation, reinserts each moved
  video at its slot before removing the old entry — a transient duplicate
  is recoverable, a transient loss is not — and refuses the reorder
  rather than risk one on an item it cannot reinsert. The canonical items
  fill the slots they already occupy on the copy and items the copy holds
  beyond the canonical home keep their places. A member-side reorder is a
  non-hub edit like a rename: it surfaces as an `order` conflict on the
  admin library page with both sequences, and the user settles it —
  accept makes the member's order canonical and fans out, reject restores
  the canonical order on that copy. Detection keys on the order watermark
  stamped with each converge run (the canonical items' sequence as it was
  left there): a pure reorder diverges it, while membership changes stay
  the items channel's. The watermark of a pending move stays on its
  recorded baseline so the member's edit is never overwritten before the
  user decides.
- **Entity freshness checker (issue #377).** Contact and event copies get
  a real freshness probe, closing the member-side create blind spot:
  convergence saw renames and record edits through the etag watermarks,
  but a contact created on a member had no watermark row to diverge. The
  checker reads the member's live collection — the same list the DAV
  REPORT already returns, one call per service carrying every item with
  its etag — and answers both row shapes the freshness pass walks: an
  item row probes its etag watermark (a member-side edit or rename
  diverges it into a record conflict; a vanished copy into a missing one),
  and the collection row probes the item count, where a member-side
  create surfaces as an items divergence against the count convergence
  fanned out. A truncated list reports nothing — a capped collection can
  neither prove absence nor a count — and a live item without an etag
  leaves the watermark comparison empty. Divergences classify into the
  same conflict queue the playlist rows feed: accept adopts member-only
  items onto the canonical home, reject keeps them local. `contacts` and
  `events` join the kinds the freshness runners walk. Google People and
  Calendar lists now carry the live etag on each source (the DAV lists
  already did), so the probe works across every entity provider.
- **Album and artist write placement (issue #375).** `albums` and `artists`
  get placement contracts (`AlbumWriteProvider` save semantics,
  `ArtistWriteProvider` follow semantics — both create-only, never
  un-saving or unfollowing) and converge runner support, closing the write
  surface gap from the readiness inventory. Spotify saves albums and
  follows artists; YouTube Music follows artists by channel subscription
  (its API surface exposes no saved-albums library). Placement matches on
  the same ladder as merge — UPC/MBID first, title + primary artist (or
  name) fallback — and records which identity matched. Member-only saves
  and follows surface as item conflicts like liked tracks. Both kinds now
  participate in sync relationships; the flipped readiness rows are in
  `docs/sync-identity.md`.
- **Liked-tracks convergence (issue #365, Phase 4b).** `tracks` joins the
  converged kinds: the daily fan-out now carries the canonical home's
  liked/saved list out to the group's other write-capable members, one
  item page per step, matching items on the durable-id ladder (ISRC/MBID
  first, duration-guarded name). Saving is create-or-update and never
  un-likes — a member's own likes survive every decision — and a member
  that lost a canonical like gets it restored. Member-only likes surface
  as item conflicts (accept adopts them onto the canonical home and fans
  out; reject keeps them local), and the collection copy row is stamped
  for the freshness pass like the other kinds. A kind opts into sync
  relationships as its identity story allows — the readiness inventory is
  `docs/sync-identity.md`.
- **Sync identity readiness (issue #365 Phase 4 / #367).** Every library
  kind now declares its cross-service identity story in the registry —
  the durable id it matches on, the fallback when that is absent, and a
  readiness verdict with what blocks it. The inventory table is
  `docs/sync-identity.md`; a test keeps the verdicts honest (a kind cannot
  join sync groups unless its row says ready, and every "no sync yet" row
  names its gap). Gaps worth closing are ticketed: album/artist write
  placement, photo identity and write surface, an entity freshness checker
  for member-side create detection, and playlist order reconciliation.
- **Sync conflicts & manual resolution (issue #365, Phase 3).** A non-hub
  edit on a converged copy is now detected from watermark divergence —
  member-side renames and record edits surface at convergence (If-Match
  refuses to overwrite), member-only items and later edits surface through
  the copy watermark the freshness pass compares — and lands in a durable
  conflict queue instead of being silently absorbed or overwritten. The
  admin **Library** page lists each conflict and offers **accept** (write
  the edit to the canonical home, then fan out to the other members) or
  **reject** (re-converge that member from the canonical home). Member-only
  items are never removed: accept adopts them onto the canonical home,
  reject keeps them local; adopting a member's deletions is refused until
  delete propagation. Resolved conflicts are kept as history and only a new
  member-side value reopens them. Convergence now also carries per-item
  etag watermarks into entity placement, so re-runs update in place with
  If-Match instead of creating duplicates. JSON surface:
  `GET /v1/admin/sync/conflicts` and `POST /v1/admin/sync/conflicts/{id}/accept|reject`.
- **Playlist convergence (issue #365, Phase 2b).** The `converge` job now
  covers playlists: each canonical playlist fans out to the group's
  write-capable members one item page per step, in canonical item order
  (order is fidelity for what convergence places). A re-run appends only
  what is missing — the member's items are read back first — and titles
  propagate through a `PlacePlaylistItems` contract extension: a non-empty
  `playlistID` with a name sets the playlist's title, so a rename on the
  canonical home renames the converged copy (Spotify and YouTube Music
  implement it). A member-side rename is counted as a conflict and left
  alone, not overwritten. The member playlist a canonical playlist
  converged to before is adopted from the copy ledger, so daily runs extend
  the same copies instead of duplicating them; playlist convergence
  therefore needs the copy ledger enabled. Creates and empty playlists
  propagate; nothing is ever deleted on a member. Pre-existing same-named
  playlists on a member are not adopted (identity matching for that lands
  with conflict resolution).
- **Outbound convergence (issue #365, Phase 2).** The `converge` sync job
  type moves a kind's data from its **canonical home** out to the group's
  other write-capable members — contacts and events first (playlists follow
  once placement preserves item order and renames). One job chains through
  the group's members, one per step, seeded as a daily **Daily outbound
  convergence** schedule per kind beside the freshness checks. Convergence
  is fan-out only: placement creates and updates, never deletes on a member,
  so member-only records survive untouched. Placement conflicts (a member
  record changed underfoot) are counted and reported, never overwritten and
  never retried in place. Successful placements stamp per-item watermark
  rows and one copy row per member, so the freshness pass sees converged
  copies like mirrored ones. Read-only members (local file imports) and
  members that cannot receive the kind are never targeted; a group with no
  canonical home or no write-capable member completes as a no-op.
- **Sync relationships (issue #365, Phase 1).** Connecting a source — OAuth,
  static credentials, or a local file import — establishes a sync
  relationship for each sync-participating library kind it provides
  (starter set: contacts, events, playlists). Rows live on the source's
  `service_connections.json` entry (`sync` block) and carry that kind's hub
  designation, kept in step with `canonical_for`: pointing `canonical_for` at
  a source reassigns the hub across the group, and the admin services panel
  edits the same designation. The first write-capable source into a group
  with no designated member claims the hub by default (admin-editable).
  Local file imports join as read-only members; sample fixtures stay out.
  Kinds opt in via `SyncParticipant` on the registry entry once their
  cross-service identity matching is strong enough to converge. Sync jobs
  that move the data follow in the next phases.

### Fixed

- **Local import store service registration derives from the spec registry
  (issue #393).** `LocalImportStoreIDs()` builds from
  `LocalImportStoreSpecs()` instead of a second hand-maintained list (the
  admin services view, sync-relationship readiness, and converge-target
  checks all read it), and `TestLocalImportStoreSpecs` pins the
  hand-written `services.go` lines — canonical name and title alias — to
  every declared store. Google Timeline gains its missing
  `"google timeline"` title alias, so maintenance issue titles attribute
  to it like the other import stores.

- **Sync job timestamps compare in fixed-width format.** The job store
  compares `next_run_at` / `lease_until` / `finished_at` lexicographically
  as TEXT in SQL, but wrote them as RFC3339Nano, which trims trailing
  zeros — so a job due at `…40.580s` was stored as `…40.58Z` and sorted
  *after* the later claim time `…40.582Z`, making fresh work look
  not-yet-due. `formatSyncTime` now emits a fixed nine-digit fraction
  (string order == clock order) and the raw format sites in enqueue/claim/
  reclaim go through it. `parseSyncTime` stays lenient, so rows written by
  older builds still read correctly. This was the intermittent
  `TestSyncWorker_RunsJobToSuccess` flake.

### Changed

- **Contact identity matching folds on the vCard UID (issue #367).** The
  contact row of the readiness inventory claimed a primary identity the
  matcher never used — cards folded on email → phone → handle → name only,
  so one card whose email had been edited on a single service came back as
  two people. A contact's cross-service vCard UID is now the strongest
  merge key: a shared UID folds cards even when every other identifier
  drifted apart. Distinct UIDs do not veto the co-primary email match (the
  UID names the card, the email names the person — one person's cards may
  carry different UIDs), and the display name stays a weak key that folds
  only cards with no email, phone, or handle, so a UID-only card still
  joins a name-only twin. The convergence conflict lookups use the same
  ladder instead of primary-key equality, and events read both source-extra
  spellings of the durable UID (`uid` and `ical_uid`). The inventory table
  and the glossary now describe the ladder that runs.
- **Placement matching prefers durable ids (issue #366).** Music placement
  now follows the merge layer's ladder: a direct ISRC lookup before name
  search, a duration-guarded name fallback (a name hit of wildly different
  length is a different recording and is no longer placed), and a
  per-item `matched_by` record (`ref` / `isrc` / `mbid` / `name`) on every
  placement result so matches and skips are explainable. YouTube Music
  exposes no ISRC and no search durations, so its name fallback is
  title-checked instead. The existence filters behind converge, repair,
  and conflict adoption use the same ladder — they were name-only, which
  would have duplicated re-recordings on every converge run. Fuzzed
  alongside the other match targets.
- **Hub cleanup completes the packaging restructure (issue #358, P5).** The
  MBID lookup moves to `internal/kinds` beside the merge domain it serves
  (`MusicBrainzLookups` over the cache seam), the operator subcommands
  (seed / import / rekey) move to `internal/cli` — one-shot tooling over
  explicit paths, with the `aegis` flag surface unchanged — and the
  pre-request and auth halves of the old `handler.go` split into `hook.go`
  and `auth.go`. `UpstreamBaseFor` folds into the `connectors.Host` file
  and the dev fake-upstream seeding folds into the startup wiring. With
  this, the tree matches the frozen target: `shared → kinds → connectors →
  library → syncjobs → admin → core`, and the design record in
  `docs/restructure-packaging.md` is complete. No product behavior change.

- **The sync domain leaves the hub (issue #358, P4).** `internal/syncjobs` is
  now the whole background-consistency surface: the durable job queue engine
  (promoted from `core/syncjobs`), the mail-ingest and mirror-repair and
  canary runners, the copy-freshness engine, and the maintenance signal
  capture — collector, bundle writer, and capture shape together (the P3
  deferral). The admin maintenance handler lands in `internal/admin` over a
  narrow capture interface, and the one ingest walk serves both the admin
  sync route and the queue through the hub's seam. The layering settles as
  a chain rather than three peers — the runners drive the data plane's
  mirror engine, and the management surface reads the queue — so
  `shared → kinds → connectors → library → syncjobs → admin → core`; the
  two HTTP surfaces still never import each other. `core/copies` stays
  dual-use beneath all of them. Runner tests move beside their sources
  with in-memory fixture hosts. Recorded refinements are in
  `docs/restructure-packaging.md`. No product behavior change.

- **The management surface leaves the hub (issue #358, P3).** `internal/admin`
  now owns the `/v1/admin/*` surface end to end: the admin UI shell and its
  embedded markup, setup flows, admin-owned writes (data grants, apps, data
  scopes, UDK overlay, connections, ownership), and the admin read models
  over sync jobs, search, mail, metrics, and the import stores. The app
  registry and data-scope store move under it (`admin/apps`, `admin/scopes`);
  the maturity catalog completes its home in `internal/connectors` and the
  provider-introspection helper lands in `internal/kinds`. The hub keeps the
  perimeter and implements `admin.Host`: config and connection views,
  hub-persisted writes (the `StateUpdate` seam), CSRF, cache invalidation,
  and the one shared mail-ingest walk. The two surfaces never import each
  other — the admin pages read the data plane's kind catalog through a
  narrow interface the hub wires. `internal/core/udk` stays a hub-adjacent
  engine (the data plane consumes it), and the maintenance capture split
  defers to the sync phase with its engine. Recorded refinements are in
  `docs/restructure-packaging.md`. No product behavior change.

- **The agent data plane leaves the hub (issue #358, P2).** `internal/library`
  now owns everything about serving library data to agents: the fixed
  `/v1/library/*` write and maintenance routes (mirror, photo share, entity
  links, merge review, copy ledger reads), the `/v1/services` content
  transport handler, the kind-registry composition behind those routes, and
  the agent-facing library copy (kind instructions, UDK hints, write-policy
  notices, data-grant notices — the pre-request hook calls into the package
  for that copy). The local search index and entity-link store move under
  the package (`library/search`, `library/links`); the generic response
  cache lands in `internal/shared`. The hub keeps the perimeter: the
  `kinds.Host` implementation, `GetValidToken` (the `connectors.Host`
  credential seam), OAuth, auth middleware, and the hook's JSON surgery.
  `kinds.ServiceView` gains `Description` so the content transport's
  block-deny copy stays intact. Mixed-file splits and the two recorded
  refinements (Host composition vs implementation; cache invalidation
  staying hub-side) are in `docs/restructure-packaging.md`. No product
  behavior change.

- **Seam vocabulary moves to `internal/shared` (issue #358, P1).** The
  shapes the kinds pipeline exchanges with the hub leave `internal/core`
  sub-packages so `internal/kinds` imports `internal/shared` only. Grant
  vocabulary (`GrantMap` with its pure method set, the access-level
  constants, `NormalizeAccess` / `AllowsMethod` / `IsAccessLevel`) moves
  out of `core/policy`, which keeps stored grant resolution (`DataGrant` /
  `DataGrants.Levels`, validation, editor view models). The request-side
  data-scope view (`shared.DataScope` with `WithDataScope` /
  `DataScopeFrom` / `Dataset` / `ServiceVisible`) moves out of
  `core/scopes`; the stored record (credentials, stored grants) stays
  there, and `WithDataScope` attaches both so the owner-vs-default-
  partition distinction survives unchanged. Search shapes move out of
  `core/search` as `SearchDocument` / `SearchQuery` / `SearchResult`, and
  `internal/kinds` binds the engine through its own `SearchIndex`
  interface instead of `*search.Index`. Kinds drops the `core/audit`
  import (its own `DecisionAllow`/`DecisionDeny` already cover it). The
  churn-guardrails table tightens: kinds → `{shared}`; the connectors and
  UDK rows lose `core/policy`. No product behavior change. Design record:
  `docs/restructure-packaging.md`.

- **CI runs only the jobs a change can reach (issue #355).** A scope job
  classifies the diff once, and the heavy jobs then run only when the
  change can reach them: Test skips structurally inert diffs (binary blobs,
  non-workflow `.github` metadata), Lint and Build run on Go changes, and
  each fuzz group runs when the code its targets exercise changed. The
  fuzz pass is split into three parallel jobs (inject, core, connectors)
  so the wall clock is the longest group instead of the sum; branch
  protection requires each of those three names in place of one `Fuzz`
  check. Nothing is taken
  on faith — unknown scope, an empty diff, an undecidable base, or a
  workflow-file edit all run the full battery, and whenever the Test job
  runs it is still the full suite with the 80% coverage floor.
  `TestCIFuzzScope` keeps the hand-listed fuzz targets and watch paths in
  sync with the sources.
- **Authorization is one lookup over one grant map (issue #347).** Every
  recognized key — agent key, invite token, app token — carries one
  kind → access-level map, and every request resolves through a single
  deny-by-default `GrantMap.Level` lookup: explicit entry → `default` →
  `none`, with opt-in kinds (places) never opened by `default`. The owner
  key ships prefilled with a permissive `default` entry when unconfigured,
  which is the only remnant of "omit = unrestricted". The two-policy
  runtime AND (owner data grants × scope grants), per-provider
  tighten-only overrides, and legacy service `grant_limits` are deleted
  from runtime, config, and the admin UI; library writes (mirror, photo
  share, entity-link mutations) are authorized by a write grant instead
  of the admin credential, and join the published API surface. The rule
  map type is `policy.GrantMap`; the admin editor's save-key mismatch
  (`types` vs `data_grants`, silently wiping grants on every save since
  the v3 rename) is fixed.
- **Data grants name routes; redaction levels are retired (issue #348).**
  A grant key is the route: `freebusy`, `events`, `transactions/totals`,
  `transactions/items`, `documents/metadata`, `places/city`,
  `places/names`, and their full-route siblings. Each route serves
  exactly one disclosure shape — its encode owns the narrowing — so a
  `freebusy`-only key is denied `/v1/library/events` outright instead of
  receiving a redacted page. The access vocabulary is `none` / `read` /
  `write` / `read-write`; the `freebusy` / `summary` / `city` /
  `precise` / `metadata` level tokens are rejected at load and the level
  machinery is gone (type-scoped validation, `AllowedLevels` kind rules,
  per-source search re-redaction, proxy-side freebusy shaping). The
  totals route fixes the old summary wrapper dropping line items before
  totals were computed. Old files' `providers` and `service_limits` keys
  are ignored on load.

- **The maintenance scanner and ticket surface join the tool.** Following
  the dashboard out of the application code (issue #335), the rest of the
  loop's outside-the-application phases now live in `cmd/aegis-dashboard`:
  `aegis-dashboard scan -repo owner/name -bundles <dir>` replaces
  `POST /v1/admin/maintenance/scan`, clustering bundle failures by
  signature and ticketing recurrent evidence as GitHub issues. The ticket
  contract (evidence block) and the gh CLI transport have one home — the
  scanner writes the contract, the record scrape reads it — and
  `-maintenance-repo` / `AEGIS_MAINTENANCE_REPO` retire with the route.
  Signal collection stays in the application: `GET`/`POST
  /v1/admin/maintenance/signals` keeps writing the self-contained bundles
  the tool reads. Issue #344.
- **The maintenance dashboard is a separate tool, not application code.**
  `cmd/aegis-dashboard` now owns the whole static-site build — model,
  scoring, rendering, the gh issue-record scrape, and signal-bundle reading
  — and collects its data from the repo's issue record, the committed
  services manifest, captured bundle files (new `-bundles` flag), and the
  connector metadata catalog. The service owes it nothing beyond artifacts
  it already writes (signal captures for the scanner, the ticket contract,
  the maturity declarations). `POST /v1/admin/maintenance/dashboard`
  retires with the move: instance views are built by running the tool over
  `<data-dir>/maintenance` (`-private` for the 0600/0700 posture,
  `-allow-scrape-failure` for the old fail-open scrape). Issue #335.
- **Mail retrieval unifies on the library API.** `GET /v1/library/messages`
  is now the one agent surface for reading messages. It takes the full
  history query set (`q`, `from`, `to`, `after`, `before`, `label`,
  `sort=asc|desc`, `include_body`) with the semantics the archive search
  always had — `from`/`to` are addresses, never time bounds; `sort=asc`
  answers oldest/first questions — and any explicit filter or `sort` walks
  the full archive with `limit`/`cursor` paging instead of the 200-row
  overview window. Filtered results come from the same merged identity
  space as the list endpoint: live provider rows and archive rows merge on
  RFC Message-ID, so a message matched through one copy keeps every
  `sources[]` entry. A fetch subroute
  `GET /v1/library/messages/{service}/{id}` returns one message as that
  merged entry with `body` from the archived copy; live rows the collection
  shows are fetchable too. The agent-facing `/v1/mail/*` retrieval routes
  (`/search`, `/status`, `/messages/…`, and the provider-shaped `/raw`)
  retire in a clean cut — no deprecation alias; ingest and status stay
  admin (`/v1/admin/mail/sync`, `/v1/admin/mail/import`,
  `/v1/admin/mail/status`). List responses are metadata-only unless
  `include_body=1`. Agent strings name one search path and one fetch path
  (#311).
- **“Data type” is retired in favor of “library kind”.** The phrase read as
  general development language and collided with the field-shape sense of
  `type` (`"type": "string"` in `capabilities.go` and `udt.go`) — the same
  word for two axes. The registry axis is already shipped as `kind` in
  `/v1/library/{kind}` and `LibraryKind`, so prose now follows the API:
  docs, admin copy, consent copy, the marketing site, and agent strings say
  **library kind** (short: **kind**). Field shape keeps **type** /
  **field type**. **Data grant** is deliberately *not* renamed to “kind
  grant” — it names what is granted (the user's data) while **library kind**
  names the slice it is keyed by, so “a data grant on kind `tracks` at
  access level `read`” keeps three distinct nouns and avoids loading one
  word with two senses. Config and response keys (`perm_type`,
  `data_types`, `available_data_types`, `writable_data_types`,
  `data_grants`) are unchanged and now documented as naming a kind.
  `docs/adding-data-types.md` becomes `docs/adding-kinds.md`; the product
  rule “Type-centric surface” becomes “Kind-centric surface”. The
  glossary-avoid lists (`docsForbidden`, `agentStringForbidden`) now reject
  “data type” in README headings, admin visible copy, and agent strings
  (#305).
- **Search index format leaves `internal/types`.** `SearchDocument` and
  `BuildSearchDocument` (the item→document flattening) move from
  `internal/types` to `internal/core/search`: the index record is
  Aegis-internal metadata, not a managed kind. `SearchSpec` stays in
  `internal/types` — kinds and schema packs declare it (like `AllowedLevels`)
  and the engine is the machinery behind that declaration. The engine no
  longer references the agent page cap: the library search handler clamps
  `limit` to `MaxPageLimit` at the API boundary (effective limits
  unchanged).
- **OwnershipEntry moves to its store package.** The user-confirmation
  record (`Confirmed` / `ConfirmedAt` / `Note`) leaves `internal/types` for
  `internal/core/ownership`, which stores it — matching `scopes.Scope`. The
  ownership connector-declaration and status shapes stay in `internal/types`
  (connectors declare them beside maturity). No behavior change.
- **Kind-rule lookups become shared plumbing.** The generic queries over
  kind rules — which optional level tokens a kind honors, whether it is
  opt-in (`DefaultNone`), and which kinds allow a level — move from
  `internal/types` to a rule table in `internal/shared`
  (`RegisterKindRule` / `MarkKindDefaultNone` / `KindAllowsLevel` /
  `KindDefaultsNone` / `KindsAllowingLevel`). Built-in kinds register at
  package init; user-defined packs register at load. This removes the
  `core/policy` → `internal/types` import (policy resolves rules through
  shared only) and unifies the two halves of opt-in state (runtime marks
  and built-in `DefaultNone` flags) into one table. No behavior change.
- **Access policy moves to `internal/core/policy` (package cleanup).** Data
  grants, permission maps, the access-level vocabulary, grant resolution
  (`EffectiveAccess` / scope-grant resolvers), and the permissions-editor
  view models left `internal/types`: they are Aegis-internal authorization
  policy, not data types. `internal/types` now holds only the data-type
  layer (neutral models, merge, kind registry). `internal/core/scopes`
  depends on `internal/core/policy` instead of the type layer, and
  connectors may import `internal/core/policy` alongside `internal/types`
  (their `GrantLimits` vocabulary). No behavior change — including UDT
  `default_access` canonicalization, which moved to pack load.
- **Library cache: aggregates not pages, coalesced fetches, targeted
  invalidation (issue #273).** The in-memory cache used to store one encoded
  response per page, so paging through N pages re-ran the full provider
  fan-out N times and concurrent identical requests (the common agent
  parallel-tool-call pattern) each fanned out on their own. The pipeline now
  caches one merged aggregate per kind+view (`library:{id}|agg` — app and
  data-scope suffixes kept) and slices agent pages from it; parallel misses
  for the same key share one fetch via a flight group (a leader disconnect
  no longer poisons the shared result). Blanket `Clear()` at the ~20
  admin/save/sync sites is replaced with targeted invalidation — by kind
  (`invalidateLibraryKind`), by service (`invalidateService`), or all
  response entries (`invalidateCaches`) — so scheduled sync jobs no longer
  wipe unrelated caches on every completion. MusicBrainz MBID lookups moved
  to their own cache and survive library invalidation (they keep the 24h/2h
  TTLs and the lookup budget), and the search-index write-behind runs off the
  response path. Degraded aggregates are still never cached, GET+200 only,
  and cache errors never fail a response. The admin cache view lists both
  caches; the admin flush-all endpoint clears both.

- **Connector `HandleProxy` implementations consolidate onto two shared
  pipelines (issue #275).** `connectors.RunProxy` (buffered JSON: token →
  cache → upstream → credential/rate-limit handling → transform →
  cache-on-200) was only reachable from the three music connectors, while
  OwnTracks and YNAB re-implemented the same pipeline line for line and four
  Google connectors each carried an identical streaming tail. `RunProxy` now
  takes the pieces those copies had diverged on — a credential resolver for
  API-key services, provider-specific credential-failure copy, an opt-in
  "403 means bad key" mapping (OAuth providers answer 403 for insufficient
  scope, which must stay visible), and a transform that may decline a payload
  so upstream error pages pass through un-re-marshaled. OwnTracks and YNAB
  are on it now, which also gives OwnTracks upstream latency metrics,
  shared 429 handling, and `ServiceConfig.CacheTTL` support — the three
  places its copy had drifted. `connectors.StreamProxy` is the streaming
  variant (forward with a bearer token, copy the response back) and replaces
  the four identical Google tails; binary downloads (Immich, Paperless,
  Google Drive export), Bluesky's mixed route table, local stores, and DAV
  stay hand-rolled on purpose. Inventory and reasoning:
  `docs/proxy-pipeline.md`.

- **Local import stores join the connector family (issue #266).** Signal,
  Quicken, and Timeline — the SQLite-backed filestore imports behind
  `-import-signal` / `-import-quicken` / `-import-timeline` — moved from
  `internal/core` into `internal/connectors` beside the named-service
  adapters. They keep the full `ServiceConnector` and provider-interface
  surfaces (capabilities, maturity, data grants, library fan-in); what
  differs is only transport (local files instead of upstream HTTP) and
  lifecycle (one-shot import). The SQLite lifecycle, import batching, and
  the item cap now have one owner in `internal/connectors/localstore.go`
  (imports commit in 200-row transactions instead of one Exec per row).
  Maturity rows and service names register beside their stores like every
  other connector; the three near-identical admin handlers collapsed into
  one import-store admin handler and the three CLI import runners into one
  `runImportCLI`, both parameterized per store. Identity keys and list
  filters (`TransactionFilters` / `PlaceVisitFilters`) moved to
  `internal/types` beside `TrackIdentityKey` so both transports compute
  them identically. Design note: `docs/local-import-stores.md`. No user-
  visible behavior change; the mail archive / Google Takeout pair is
  explicitly out of scope for this move.

- **Hook-health and injection engines leave the hub (issue #346).** Two
  self-contained extractions from `internal/core`, no product behavior
  change. The Aperture hook-health engine (`HookHealth` ring, report
  derivation, `analyzeApertureConfig` / `expectedApertureHookConfig`)
  moves to `internal/core/hookhealth`; `CheckApertureConfig` stays as a
  thin `*Server` wrapper and `hook_skip.go` stays in the hub. The
  pre-request injection block (`injectRequestInstructions`,
  `detectBodyShape`, and the per-shape carriers — pure JSON surgery with
  no `*Server` / `*Config` refs) moves to `internal/core/inject` with
  its unit and fuzz tests. The request body-shape tokens (`chat` /
  `anthropic` / `responses` / `unknown`) are the vocabulary both
  engines exchange, so they land in `internal/shared` beside the other
  seam shapes. The optional HTTP-helper extraction (`clientip.go` /
  `httphardening.go`) is not done: its stated precondition (a
  `websec`-style package wanted for other reasons) does not hold.

### Fixed

- **Search index no longer stores reduced views or keeps deleted items
  (issue #272).** `indexLibraryDocuments` ran on every uncached library list
  and wrote whatever the *caller* was allowed to see, keyed only on
  `(kind, dataset, item_id)`. A free/busy app listing events (or a
  metadata-only app listing documents) therefore overwrote the owner's full
  rows with the redacted payloads, so a later `?q=` returned fewer fields
  than the owner has — or missed matches on fields the redaction blanked.
  Index writes are now gated on the request being at the partition's
  owner-tier view (`libraryIndexWriteable`); a reduced fetch never touches
  the index, and the cold-index bootstrap behind `?q=` fetches at owner tier
  (`ownerViewRequest`, which drops the app identity and scope-grant
  tightening while keeping data-scope dataset visibility). Separately,
  `SearchIndex.Upsert` never deleted, so a contact removed upstream or a
  deleted Paperless document kept matching `?q=` forever. `SearchIndex.Sync`
  now upserts and then drops rows a complete fetch refutes — absent from the
  fetch and vouched only by sources that answered `ok` without truncating.
  Degraded, truncated, and unseen sources are fail-open: their rows survive,
  and a vouch from a source outside the fetch is preserved on upsert so a
  merged row cannot be refuted behind a sick provider's back. `docs/api.md`
  freshness note rewritten to match.

- **Denial audit rows now carry `client_ip`.** Auth denials (`denyStatus`)
  and service-proxy denials recorded through `recordAccess` directly, which
  skipped the trusted-proxy client-IP fill that `recordAccessFrom` applies —
  so `reason=auth` / proxy denial rows had an empty `client_ip` column while
  every other request-path row resolved it. All five call sites fill it now.

- **Hardening follow-ups from the external-access security review (issue
  #253).** Weak operator-chosen credentials are refused behind a trusted
  edge (`api-key` / `admin-api-key` must be ≥ 32 characters — on a
  published listener those keys are the perimeter and the rate caps only
  slow guessing). Rate-limit counters evict in batches (~10% of the key
  cap per pass) instead of one entry per insert. 429s coalesce to **one
  audit row per key per window** (every damp still bumps the metrics
  counter) so a flood cannot wash real evidence out of `audit_log.db`.
  Failed-authentication counting now ignores credential-less 401s
  ("tailnet identity required", probes) — only presented-credential
  failures are guesswork. Deny logs carry both the raw peer and the
  resolved `client_ip`; `client_ip` is flagged as personal data in the
  observability docs; the fixed-window 2x burst is documented as accepted.

### Added

<<<<<<< HEAD
- **Split listeners for external access (issue #149, phase 1; re-landed —
  the original merge stranded on a stale stacked branch).** The surface
  can be served on two listeners per `docs/external-access.md`: the **API
  listener** (`-addr`) carries the agent/external routes and may be published
  behind TLS; the **admin listener** (`-admin-addr`, tailnet/loopback only —
  anything else is refused at startup) carries policy and setup surfaces and
  stays in-tailnet. The API listener serves an explicit **allowlist**
  (`POST /v1/pre-request`, library reads, `/v1/services/*` content transport,
  mail search/status, `GET /v1/auth/status`, `POST /v1/apps/token`/
  `revoke`, health probes) — unlisted routes answer 404 there and default to
  the admin side, so a newly registered route cannot leak onto the published
  surface. With `-external-access` (requires `-admin-addr`) the API listener
  accepts **invite tokens and app tokens only**: no ambient identity is
  resolved there and the shared agent key is refused, so a transcript leak
  never becomes internet-wide read. The admin listener serves the agent tier
  as well, so Aperture and tagged hosts keep ambient identity and the agent
  key with no migration. Per-listener base URLs (`-admin-base-url`) keep
  OAuth redirects and CSRF origin checks on the right origin. Merge review
  and the copy ledger stay admin-side (they are not data-type grants).
  Single-listener deployments are unchanged. Follow-ons: scope-grant
  enforcement (deny-by-default), invite minting/rotation with hashed
  storage, and rate limiting with trusted-proxy config.
=======
- **External-access hardening (issue #253, phase 4).** The last contract
  item before a public bind is a supported deployment:
  - **Rate limiting on auth and token surfaces** (`rate_limits` config) —
    per-client-IP request damping on `/v1/apps/token`, `/v1/apps/authorize`,
    `/v1/apps/revoke`, and `/v1/auth/*`, plus per-IP and per-token failure
    caps on failed authentications everywhere, **including the admin
    surface** (lockouts answer 429). The per-token counter keys on the
    SHA-256 of the presented credential, so one hammered key is bounded
    whatever the source IP; per-IP keys bucket IPv6 by `/64` (privacy-
    extension rotation makes per-address caps meaningless). Defaults: 60
    req/min, 10 failures per IP and per token per 5 min; negative disables
    a cap and `window_seconds: -1` disables the failure caps (it is not a
    permanent lockout). Per-IP caps are **skipped for loopback peers when
    `trusted_proxies` is empty** — a same-host edge would put every caller
    in one bucket and let one attacker lock out the whole deployment — and
    requests that resolve a tailnet identity are exempt entirely (ambient
    identity is not a guessable credential). Counters are fixed-window,
    memory-bounded, and best-effort — brute-force damping, not an
    availability guarantee (body caps and edge limits still cover volume).
  - **Trusted-proxy client IPs** (`trusted_proxies` + `client_ip_header`
    config) — forwarded headers are believed only from listed proxy
    addresses, and **exactly one header is read** (`x-forwarded-for`, the
    default, with the rightmost-untrusted walk; or `x-real-ip` for edges
    that overwrite it) — never a fallback chain, so a client-supplied value
    in the unused header cannot forge the client IP. Without the list,
    forwarded headers are ignored entirely. Startup **refuses** the
    combination of `trusted_proxies` with Serve identity trust (`auto` /
    `tailnet`): a generic edge forwards client-supplied
    `Tailscale-User-Login`, which the local-peer gate would trust into
    admin. Rate limits and audit both resolve through this.
  - **External-principal audit fields** — invite-token principals now audit
    as `scope:<id>` (previously the shared `api-key` label), and audit rows
    carry the resolved `client_ip` (column added with an automatic
    migration for existing `audit_log.db` files). Rate-limit denials audit
    as reason `rate_limited`.
  - **TLS edge deployment notes** in `docs/external-access.md` (edge
    terminates TLS, sets the client-IP hop, never publishes the admin
    listener) with the `trusted_proxies` / `rate_limits` shape in
    `docs/configuration.md`.
>>>>>>> origin/main

- **Invite lifecycle with hash at rest (issue #253, phase 3).** Data-scope
  credentials — the invite tokens external principals hold — are now
  administered like app tokens instead of by editing `data_scopes.json`:
  `POST /v1/admin/data-scopes` mints, `POST /v1/admin/data-scopes/{id}/rotate`
  re-issues, and `PATCH /v1/admin/data-scopes/{id}` disables/renables (or
  retunes `name` / `grants` / `read_only`). Plaintext invite tokens return
  only from mint and rotate; `data_scopes.json` (version 2) stores just the
  SHA-256 hash (`api_key_hash`) plus a non-secret `api_key_hint`, matching
  the `apps.json` posture. Legacy files with plaintext `api_key` entries are
  migrated to hashes on load. Generated tokens carry an `aeg_invite_` prefix
  so they cannot be confused with app tokens or the agent key; lookup stays
  hash-based and prefix-agnostic for operator-chosen keys.

- **Scope-grant enforcement: deny-by-default for invite tokens (issue #253,
  phase 2).** The fail-closed scope-grants resolver is live and enforced at
  the existing seams — library aggregation, content transport, mail routes,
  pre-request injection, and per-scope cache keys. An external principal's
  `grants` map is now the **complete allow list**: an unlisted type resolves
  to `none`, a reserved `default` entry covers unlisted types only, a listed
  type with an empty entry (or only provider overrides) resolves to `none`,
  and provider entries tighten a stated level without ever opening a closed
  type. Opt-in types (places) still need an explicit name. The resolver is
  `types.ScopeGrantsAccess` / `ScopeTighten` — deliberately separate from
  `DataGrants.Access`, which keeps owner-tier "unset = unrestricted"
  semantics. Effective access ANDs both layers (same as app tokens): a scope
  grant can never open what owner data grants closed. Redaction-level kinds
  (freebusy events, summary transactions, city/precise places, metadata
  documents) now pick up their level from the ANDed view, so a
  freebusy-only principal sees redacted rows even when the owner tier is
  read. **Migration:** scopes relying on "empty grants = full read" must set
  `"grants": {"default": {"default": "read"}}` (the demo pack already
  does) — an empty `grants` map now denies everything. Each row of the
  resolution table is a test case, and the isolation contract gains a
  principal holding no grants.

- **Sync-maintenance dashboard, published at every release (issue #239).** An
  entirely build-time generated static site — one page per service
  connection with history and success / stability / confidence marks —
  regenerates on every merge to main and ships with the marketing site
  (`site/maintenance/`, linked from the site nav). The release build runs
  `cmd/aegis-dashboard`, which scrapes the repo's issue record through the
  ticket surface's `gh` transport: the loop's sync tickets in full lifecycle
  plus reported issues behind an explicit allowlist (a `bug` label or closure
  by a fix-convention PR) naming a service — open problems count against the
  fix rate, completed ones read as historical fixes. Marks measure
  maintenance responsiveness — fix rate, quietness since the last recorded
  failure, record depth — not live sync outcomes. `site/maintenance/services.json`
  is the committed manifest naming the pages and the drift-injection harness,
  whose page is annotated as deliberately unstable (its heavy, unstable
  activity is the point). The instance view stays on
  `POST /v1/admin/maintenance/dashboard`, building the same pages from that
  instance's signal bundles (which gain a `by_service` rollup) plus its own
  issue scrape, fail-open.

- **Drift-injection harness for the sync-maintenance loop (issue #86).** A
  dev-only fake provider (`-fake-upstream`, mounted at
  `/demo/fake-upstream`) serves a Spotify saved-tracks shape with switchable
  failure modes — `healthy`, `empty`, `http-500`, `http-401`, `garbage`,
  `drift-items` (the `items` array renamed to `entries` — the issue #240
  migration), and `drift-unmapped` (renamed to a name no adapter knows —
  the silent-degradation shape the loop must catch). A new `canary` sync job type fetches one saved-tracks
  page through the configured endpoint and fails on errors or on that
  incoherent shape (total > 0, zero items; a genuinely empty library is
  health), so injected drift becomes sync-job failures, signal bundles, and
  scanner tickets without waiting for real provider drift. The harness seeds
  placeholder tokens for services pointed at the fake — only under the dev
  flag, never on a real instance. `TestMaintenanceLoop_FakeDriftToTicket`
  drives the whole chain in CI. Walkthrough: "Driving the loop without real
  drift" in `docs/sync-maintenance.md`.

- **Maintenance scanner: sync-failure tickets as GitHub issues (issue #86,
  phase 2).** `POST /v1/admin/maintenance/scan` reads the captured signal
  bundles and clusters failures by normalized signature (service, job type,
  error class, and an error shape with ids, URLs, and status codes
  collapsed). Recurrent signatures — two or more distinct bundles — are
  ticketed as GitHub issues (label `sync-failure`, one issue per signature,
  deduped by a body marker); freshness findings (stale/missing copies)
  ticket straight from the latest bundle, since the rollup is state rather
  than an event stream. One-off flake stays a metric. The issue body carries
  the phase-3 input contract in a scanner-owned evidence block
  (`repro_state`, version-stamped observations, fixture/test slots) that
  rescans rewrite idempotently without touching triage prose or labels;
  flipping the `needs-fixture` label to `ready` is how triage promotes a
  ticket into the fix loop. Ticketing is enabled with
  `-maintenance-repo owner/name` (via the `gh` CLI — no service token) and
  triggered by a local scheduled job for now; the scanner reads only bundle
  paths so it can move to cloud compute later. There is deliberately no
  local defect store.

- **Sync maintenance phase 1: signal bundles and repro fixtures (issue #86).**
  `GET /v1/admin/maintenance/signals` reports a self-contained observation
  bundle — build stamp, sync-queue rollups, up to 20 recent failed jobs with
  scrubbed error text, and the copy freshness rollup — and `POST` captures it
  as a0600 `signals-<UTC>.json` under `<data-dir>/maintenance/` for the
  scheduled scanner. `/metrics` gains `aegis_build_info{version,commit}` so a
  failure can be attributed to the build that produced it. Connectors gain
  repro fixtures (`internal/connectors/repro.go` + `testdata/repro/`):
  scrubbed request/response captures that replay through `httptest` on the
  configured-endpoint seam, with a `ReproRecorder` for live capture, a
  scrubber that drops credential headers and redacts secrets (always applied
  on save), and link rewriting so paginated captures replay offline. A
  scrubbed Spotify saved-tracks capture (null `track` items + pagination)
  ships as the first regression fixture. The long-term approach — loop
  phases, ticket schema, fixture rules, review tiers, guardrails — is
  documented in `docs/sync-maintenance.md`.

- **Admin visibility for the library search index (issue #178 follow-up).**
  `GET /v1/admin/search/status` reports enabled/path plus each kind's
  searchable flag and indexed document count. The admin Library tab marks
  searchable kinds with `q=` count chips and shows the current kind's index
  depth in the source-overview title, the Home map gained a "Search index"
  store node next to the token vault and data cache, and the Runtime
  endpoints card documents `?q=` and the new status route.

- **Library search (`q=`) with a pluggable per-kind index spec (issue #178).**
  Each `LibraryKind` (and user-defined schema pack via a `search` object)
  declares which neutral fields are searchable; a shared SQLite FTS5 index
  (`search-index.db`, dataset-partitioned like the mail archive) answers
  `GET /v1/library/{kind}?q=…`. The index is refreshed write-behind on every
  library fetch and cold-starts from one live fetch on the first query. Hits
  pass the same data-grant, app-scope, and dataset gates as the list surface,
  and level-sensitive kinds (documents, places, transactions, events)
  re-apply their access-level redaction to index-hydrated payloads. The mail
  archive's `mailFTSMatch` was folded into the shared `ftsMatchExpr`, which
  prefix-matches the final token (`rain` finds “Raining Blood”). Elasticsearch
  was evaluated and rejected: a JVM service is the wrong weight for a
  single-user tailnet, and the type-layer spec is the seam that keeps the
  engine swappable.

### Fixed

- **Spotify paging reads came up silently empty when the provider renamed
  the `items` array (issue #240).** Every paging read — mirror source and
  library connector alike — keyed on `items` alone, so a contract change
  yielded an empty library with no error while `total` still claimed
  contents. Found by the drift-injection loop (the canary's total>0 /
  zero-items guard ticketed it as `sync-failure` #240); fixed by routing
  every read through one `connectors.SpotifyPagingItems` helper that knows
  the `items` → `entries` migration, so the next rename has exactly one
  place to land. Repro fixture + red tests ride along.
- `entity_links.json` was the one state store still written with plain
  `os.WriteFile`, so a crash could truncate it and silently drop the
  operator's confirmed identities. It now goes through `atomicWriteFile`.
- `EffectivePermissions` / `EffectiveAccess` handed live `typePolicies` and
  `GrantLimits` map references to an unlocked caller after releasing `RLock`.
  The only in-place mutator is `SeedDataGrant`, which today has no production
  caller, so the escape was latent rather than reachable — but the read lock
  is now held across the whole resolution so it cannot become a race. A
  regression test drives concurrent `SeedDataGrant` + reads under `-race` and
  fails on the old code.
- `shouldSkipMatching` read `hookSkip` without the lock `Reload` (SIGHUP)
  writes it under, so a reload racing live hook traffic was a data race.

### Changed

- **Docs/contract: external access is the multi-user path (issue #149) —
  trust-model rewrite, no behavior change in this entry.** The contract
  later code PRs are reviewed against stops assuming "tailnet = perimeter"
  for every surface. The model is now **two listeners**: a publishable
  **API listener** whose perimeter is the *credential* (invite tokens and
  app tokens only — the owner-tier agent key stays tailnet-side), and an
  **admin listener that stays in-tailnet** and is never published. External
  principals authenticate with **invite tokens** (data-scope keys), are
  **deny-by-default** on data types (scope grants are the complete allow
  list; a reserved `default` entry covers "share everything read-only"), and
  are never admin. Ambient Tailscale identity (Serve headers / WhoIs) must
  never be trusted on an externally reachable listener — the old
  always-on `ServeHeaderResolver` trust is called out as a landmine to fix
  before any public bind (startup refusal, not a warning). Hash-at-rest for
  invite tokens, a fail-closed scope-grants resolver, an API route
  allowlist, and rate limiting with trusted-proxy config are contract
  requirements the implementation must meet. No self-service signup,
  passwords, OIDC, or instance federation in this phase; another Aegis
  instance is just a caller holding an invite token. `SECURITY.md`,
  `docs/threat-model.md`, `docs/data-scopes.md`, `docs/glossary.md`,
  `docs/configuration.md`, the demo runbook/nginx (admin now dropped at the
  edge), and the AGENTS.md non-negotiables follow; the listener split,
  grant enforcement, invite lifecycle, and rate limiting land as code next.
  Design note: `docs/external-access.md`.
- `POST /v1/mail/sync` and the admin mail-sync routes now run the same ingest
  implementation as the sync queue (`doMailIngest`) instead of a parallel
  inline copy, so the two surfaces cannot drift. The request and response
  contract is unchanged.
- `import_snapshot` is no longer a reserved-but-unimplemented job type: it is
  the snapshot-import type (Google Takeout), matching the job table on issue
  #227. `ingest` is live cursor paging (Gmail). Existing `ingest` jobs naming
  `service: google-takeout` still run through the same code path.
- Sync jobs renew their lease while a step is running (every third of the
  lease window) and the step winds down if ownership is lost. A long mirror
  step — hundreds of name-based track lookups — could previously outlast the
  fixed lease and be reclaimed mid-write.

### Added

- Mirror and repair jobs on the sync queue (issue #227, phase 3): `mirror`
  turns the one-shot `POST /v1/library/mirror` copy into queued work that
  finishes the whole list — each step reads one source page and **appends to a
  single target playlist**, so a 500-track playlist is one playlist on the
  target rather than one per batch. The target adapters gained
  `placeTracks(playlistID, name, tracks)` (create-or-append) and the source
  adapters gained cursor-paged reads, so a chained step costs one upstream
  page instead of re-walking the list. `repair` is the executor surface for
  "this backup drifted, fix it": it re-runs a mirror and **skips what the
  target already holds**, matched by name and artist — the same identity
  mirror uses across services — so a repair converges instead of duplicating.
- Per-service concurrency caps (`-sync-service-concurrency`, default one job
  per service) so one provider's quota cannot starve the rest of the queue.
- Queue pause/resume: `POST /v1/admin/sync/pause` and
  `POST /v1/admin/sync/resume` hold work globally or per service. Queued jobs
  for the scope move to `paused`, new enqueues land there too, and the claim
  filter skips paused scopes. The Data sync panel shows the paused state and
  a Pause/Resume control.
- Copy freshness checks and sync schedules (issue #227, phase 2): a
  `freshness_check` runner that walks the copy ledger and stamps
  `status` / `last_checked_at` by comparing each copy's live version
  descriptor (`snapshot_id` / `item_count` for mirrored playlists and liked
  tracks on Spotify and YouTube Music; the recorded export path for Google
  Takeout snapshots) — observational only, never writing to a source service.
  Only version tokens present on both sides are compared, so an omitted
  `snapshot_id` or a renamed playlist cannot produce a false `stale`. Services
  with no checker (Bluesky shares, per-item CalDAV/CardDAV/Google etags) are
  left untouched and reported as **unchecked** rather than guessed at.
- Recurring sync schedules: templates with their own `next_run_at` that feed
  the queue on a cadence and re-arm themselves. First start seeds a daily
  copy-freshness pass for `messages`, `playlists`, and `tracks`; the seed
  never clobbers an operator's pause or edit. Pause/resume via
  `POST /v1/admin/sync/schedules/{id}/enable|disable`.
- `GET /v1/admin/sync` now returns a per-kind `freshness` rollup
  (`in_sync` / `stale` / `missing` / `unknown` / `unchecked` / `total` /
  `last_checked_at`) and the `schedules` list; the Advanced → Data sync panel
  shows both.
- Queue-based data synchronization (issue #227, phase 1): a durable SQLite
  sync job queue co-located with the copy ledger, an in-process worker pool
  with lease-based claiming and backoff, and a mail-archive `ingest` runner so
  Gmail page batches chain through the queue instead of a caller loop. Admin
  surface `GET/POST /v1/admin/sync` plus `POST /v1/admin/sync/{id}/cancel`,
  an Advanced → **Data sync** panel (queue state, per-job progress, "Sync mail
  now"), and Prometheus sync series (`aegis_sync_jobs_total`,
  `aegis_sync_retries_total`, `aegis_sync_job_duration_seconds`,
  `aegis_sync_queue_depth`, `aegis_sync_last_success_timestamp_seconds`).
  New flags: `-sync-jobs` (defaults to the copy-ledger path so job completion
  and copy stamps share one transaction) and `-sync-workers`. Fail-open: an
  empty `-sync-jobs` disables the queue and every request-driven sync surface
  keeps working. Store choice (SQLite over PostgreSQL) is recorded on the
  issue.

### Fixed

- Copy freshness walks page on the ledger's numeric rowid (`CopyCheckRow`)
  instead of the `cpy_<hex>` display id, which is not sortable and silently
  broke chained batches.
- Pre-request hook no longer intercepts software-development messages that
  mention service names as identifiers (issue #205). Built-in development
  detection (code fences, source file paths, Aegis repo markers) plus optional
  `hook.skip_patterns` regexes skip matching and allow the request unchanged.

### Security

- **Serve identity headers can no longer be forged (issue #149 landmine).**
  `Tailscale-User-Login` and friends are request headers — on any socket a
  LAN or tailnet peer could reach directly (the default `-addr :8080` bound
  all interfaces), one forged header passed the default admin rule and became
  full admin. Three layers close it: (1) `ServeHeaderResolver` trusts headers
  only from a **local peer** (loopback or an address on this host's own
  interfaces — the hop `tailscale serve` or a same-host proxy makes);
  `RemoteAddr` is the accepted connection's address and cannot be forged, so
  from a remote peer the headers are ignored and resolution falls through to
  WhoIs; (2) `-addr` now defaults to `127.0.0.1:8080`; (3) with Serve
  identity trust (`auto`/`tailnet` auth mode), startup **refuses** a wildcard
  or LAN bind — sound binds are loopback behind `tailscale serve`, the
  Tailscale IP, or `-auth-mode api-key` (no ambient identity to forge).
  Existing deployments binding `:8080` in `auto`/`tailnet` mode must pass
  `-addr 127.0.0.1:8080` (or the Tailscale IP) after upgrading. Landed ahead
  of the external-access listener split as its prerequisite.
- CI secret scan (gitleaks) over the full tree and history, with an allowlist
  for operator snippets and test fakes. `public_hygiene_test.go` fails the
  Test job if private host/path/email patterns reappear in the worktree.

### Documentation

- Refresh the marketing site (`site/`) for current product language (data
  grants, access levels, service limits) and add the F.A.Q. from issue #177
  (#196).
- Split the monolithic README into an entry point plus reference docs
  (`docs/api.md`, `docs/configuration.md`, `docs/connect/*`, `docs/observability.md`,
  `docs/development.md`).
- CI checks local markdown links/fragments and keeps README headings and admin
  UI visible copy free of issue numbers and glossary-avoid terms.

## Earlier milestones (issue references)

These landed before the docs split; see the linked issues for design notes.

| Area | Issues | Notes |
|------|--------|-------|
| Named-service connectors + type-centric library | #119, #15 | `/v1/services` is content/ingest only; library kinds live in `internal/types` |
| Entity resolution / merge | #4 | Prefer ISRC/UPC/MBID over name |
| Canonical sources / mirror | #16 | `canonical_for` marks the non-Aegis home; mirror is explicit copy |
| Data grants + service limits | #148, #160 | Type-owned policy; service maps only tighten |
| User-defined types (schema packs) | #15 | Packs load into the same aggregate pipeline |
| Token encryption of static credentials | #101, #184 | AES-256-GCM + PBKDF2; rekey via `-token-new-pass` |
| Pagination contract | #185 | Shared `next_cursor` / `total` / `truncated` |
| Admin auth (admin vs agent) | #181 | Agent credentials never admin |
| CSRF / origin protection | #182 | Writes check Origin |
| Places / location redaction | #142 | Default `none`; city / precise ladder |
| Documents / Paperless | #143 | Metadata vs read ladder |
| Mail archive + Signal / Takeout import | #168 | Local stores; no cloud mail storage |
| Copy ledger | #76 | Durable known-copies map |
| Hook body shapes (OpenAI / Anthropic / Responses) | #103 | Fail-open on unknown shapes |
| Library source overview | #162 | Admin map of sources → types |
| Photos ↔ places join | — | Timeline + OwnTracks feeds |
| CalDAV / CardDAV | #146 | Nextcloud, iCloud, Fastmail |
| App data grants (third-party tokens) | #131 | Scoped `aeg_app_…` tokens |
| Terminology pass (glossary) | #174 | Prefer *data grant*, *canonical home*, *content transport* |

## Maintainer docs

Process notes (worktrees, PR shape, coverage floor) live in [`AGENTS.md`](AGENTS.md),
not here.
