# Glossary

Canonical English names for Aegis concepts. Product docs, admin UI, agent
injection text, and coding-agent notes should prefer these words. Issue
[#174](https://github.com/fudomunro/aegis/issues/174) tracks remaining surface
passes (agent strings, admin copy) that still use older synonyms. Issue
[#305](https://github.com/fudomunro/aegis/issues/305) retired “data type” in
favor of **library kind**.

Code identifiers and JSON field names stay as they are — this glossary is for
prose. See [`core-concepts.md`](core-concepts.md) for the full concept
inventory and [`audience-map.md`](audience-map.md) for who each surface talks to.

---

## Service, connector, connection

| Prefer | Means | Avoid as a synonym for |
|--------|-------|------------------------|
| **Service** | Named upstream brand and its `services[]` config row (Spotify, Gmail, Immich, …) | The Go adapter; the OAuth credential |
| **Connector** | The Go adapter implementing `ServiceConnector` (`internal/connectors`) | The named brand in product prose |
| **Connection** | OAuth credential entry in top-level `connections{}` (`connection` + `oauth_scopes`) | The service itself; a non-OAuth credential (API key, MusicKit key) is a **static service credential** on the service surface, not a connection |
| **Static service credential** | A non-OAuth login on a service surface, held in the service's `credentials` map (Immich's API key, an IMAP/POP3 username+password pair) and stored encrypted — never in `service_connections.json` | Not a **connection** (OAuth) and not a header: protocol transports carry a credential pair, not HTTP headers |
| **Developer token** | The MusicKit JWT Aegis signs from the operator's key to call the Apple Music API | Not a user credential and never agent-visible; the **Music User Token** rides beside it |
| **Music User Token** | The user's Apple Music authorization, issued in a browser through MusicKit JS and stored encrypted on the `apple-music` service | Not OAuth and not the **developer token**; long-lived, revocable from the user's Apple ID |
| **Connection maturity** | Coverage of one connection: of the kinds the service offers, how many Aegis serves through it, and how completely it fills their fields | Not an operational score — the sync dashboard's success / stability / confidence are separate; prefer **maturity** alone once the page is in view |
| **Transport** | How a connection reaches its service: `api` / `protocol` / `reverse-engineered` / `export/archive` | The maturity modifier; not the content-transport APIs |
| **LinkedIn connections** | 1st-degree connections imported from a LinkedIn data export; the rows behind the `linkedin` source on the contacts kind | Not a **connection** (the OAuth credential); LinkedIn has no public connections API, so these arrive by import |
| **GitHub contacts** | Organization members and followed users fetched from the GitHub API; the rows behind the `github` source on the contacts kind | Not repos, issues, or activity — those are out of scope; not the OAuth **connection** credential |
| **Microsoft mail** | Outlook / Microsoft 365 mail fetched over Microsoft Graph; the rows behind the `microsoft-mail` source on the messages kind, live and into the local mail archive | Not a mail **mirror** — nothing copies mail between services; content stays on Microsoft Graph |
| **IMAP mail** | Mail fetched over IMAP (RFC 3501) from any server that speaks it; the rows behind the `imap-mail` source on the messages kind, live and into the local mail archive | Not a named provider API — the service-neutral **protocol transport**; content stays on the IMAP server |
| **POP3 mail** | Mail fetched over POP3 (RFC 1939) from any server that speaks it; the rows behind the `pop3-mail` source on the messages kind, into the local mail archive | Not a named provider API — the service-neutral **protocol transport**; content stays on the POP3 server |

Config keys stay `services`, `connections`, `connector` is code-only.

---

## Kinds and library

| Prefer | Means | Notes |
|--------|-------|-------|
| **Library kind** | One library dataset (playlists, tracks, photos, …) — the registry entry and URL kind for it (`/me/{kind}`) | Code: `LibraryKind`. URL segment: `kind`. Short form **kind** once in context. Do not call this a “data type” |
| **Field type** (or **type**) | Shape of one field: `string` / `integer` / `boolean` | Schema `type:` key, `Parameter.Type`, `UserDefinedField.Type`. Never a “kind” |
| **Neutral model** | Provider-agnostic response shape (`Playlist`, `Track`, `Contact`, …) with `sources[]` | Provider quirks stay in connectors |
| **Unified library** | `/me/{kind}` aggregates across services | |
| **sources[]** | Per-item provenance (service, id, url, `canonical`, `copy`) | Field name unchanged |
| **Canonical home** (or **canonical**) | Non-Aegis authoritative home for a kind (`canonical_for`) | Avoid “home copy”, “foreign canonical” in product prose |
| **Entity merge** | Folding music/photo/event rows into one item (ISRC/UPC/MBID/…) | Not for contacts |
| **Photo identity** | The extensible signal-based ladder identifying "the same photo" across services (content hash first, capture metadata `taken_at + dimensions` fallback; filename alone never matches) | Extensible for future identification and hygiene/cleanup methods (perceptual hashes, provider duplicate cluster IDs, custom rules) via `PhotoMatchLadder` in `internal/kinds`. Distinct from **entity merge**, **identity matching** (contacts), and the provider **match ladder** |
| **Photo write surface** | The typed provider seam (`PhotoWriteProvider`, `PhotoDeleteProvider`, `PhotoTrashRestoreProvider`) and kind-owned converge/delete ops that move or remove photos on write-capable photo libraries | Original bytes stream ephemerally in memory only — Aegis never stores media. Distinct from `POST /me/photos/share`, which publishes publicly to Bluesky |
| **Identity matching** | Folding contacts/people on vCard UID / email → phone → handle → name | Not for playlists/tracks |
| **Match ladder** | The resolve order a write-side connector walks to turn one neutral entity into a provider id: service-local reference → exact entity id (ISRC/UPC) → guarded name search. No hit is reported as a skip and not placed | Per-service placement matching. Not **entity merge** (catalog-level identity) or **identity matching** (contacts); not the **converge plan**, which decides *what* to place — the ladder decides *which provider id* an entity becomes |
| **Entity link** | User-confirmed cross-service identity (`entity_links.json`) | |
| **Copy ledger** | Durable record of mirrored/backup copies | |
| **Delta token** | The change-feed resume marker (e.g. Graph `/delta`) recorded as the collection copy row's **watermark**, so each source+member pair's next converge resumes instead of re-reading the whole collection | Not a page cursor (chained within one job) or an etag watermark (per-item) |
| **Mirror** | The queued explicit copy of a playlist/liked tracks to another service (sync job type `mirror`) | Not automatic write sync; consistency comes from **convergence** on the **sync relationship**. Retired: the one-shot `POST /v1/library/mirror` API |
| **Sync relationship** | Per-(connection, Kind) pairing established when data is connected; sync jobs keep that Kind's members consistent with its **canonical home** | Not a **sync job** (queue unit) or **sync maintenance** (connector-reliability loop); see the sync-word table below |
| **Sync group** | All sync relationships for one library Kind — the connected sources that provide it | One member is the **canonical home**; a local file import is a read-only member |
| **Data ownership** | Per-kind completeness and user attestation (*"I have all my …"*) answering *"where is my data?"* across sources under management, unused routes, freshness, agent access, and configured source issues (`ownership.json`, `/v1/admin/ownership`) | Owns the per-kind completeness and confirmation model; shares the same user question (*"where is my data?"*) and goal (*"put my data in Aegis"*) as **data coverage** |
| **Data coverage** | Instance-wide completeness assessment and automated work-generation process built directly on **data ownership** to answer *"where is my data?"* (*"Did Aegis capture all your data today?"*) and drive engineering work where Aegis lacks support (`coverage.json`, `/v1/admin/coverage`) | Same user question and long-term goal as **data ownership** (*"put my data in Aegis"*), different technical process: reuses `OwnershipStatus` and `ownership.json` confirmations rather than duplicating them, and turns unsupported connected-service gaps and user check-ins into scrubbed **coverage work items** |
| **Coverage gap** | One detected missing piece of data capture on a configured service, connector, or user check-in, classified by gap class (`setup_gap`, `capture_gap`, `grant_gap`, `connector_gap`, `support_gap`) | `setup_gap` / `capture_gap` / `grant_gap` and data ownership's `unused_routes` guide immediate admin capture; `connector_gap` and `support_gap` produce scrubbed **coverage work items**. Unconfirmed kinds live in **data ownership** (`OwnershipStatus.Confirmed`) |
| **Coverage check-in** | The operator's response to *"Did Aegis capture all your data today?"*, confirming kinds directly in `ownership.json` and parsing missing data locally into capture actions and generalized coverage opportunities | Raw prose stays locally in `coverage.json` (`0600`) and never enters exported maintenance bundles or public issues |
| **Coverage work item** | A scrubbed, generalized engineering proposal describing missing connector, field, import, or kind support, ready to become a GitHub issue | Never carries raw operator check-in prose or personal identifiers |
| **Convergence** | The sync job that moves a kind's data from its **canonical home** out to the group's other write-capable members | Job type `converge`. Fan-out only — never deletes on a member; a member-side edit surfaces as a **Conflict**. Not **mirror** (deliberate pairwise copy) |
| **Converge plan** | The kind-owned declaration of how **convergence** and conflict resolution read, match, and place one kind | Lives beside the kind's data with its routes and stamping. The sync engine stays a reconciliation policy over kinds — it schedules, chains, retries, and records; it never names a kind |
| **Conflict** | A non-hub edit on a member copy, resolved by **accept** (make the edit canonical, then fan out — or confirm a pending deletion) or **reject** (re-converge the member, or keep a diverged copy on a delete) | Detected from watermark/freshness divergence. A resolved conflict is kept as history; only a new member-side value reopens it. Accepting a `missing` conflict adopts the deletion onto the canonical home via a **sync tombstone**; diverged copies during delete propagation raise a `delete` conflict |
| **Sync tombstone** | Durable record that an item on a sync group's **canonical home** was affirmatively deleted, retained within a recovery window (default 30 days) | Lives in `sync_tombstones` independently of the deleted resource and copy ledger so it survives the delete it records and supports **tombstone restore**. Distinct from copy freshness `missing` (unexplained absence) |
| **Delete propagation** | The sync job (`delete_propagate`) that converges write-capable members of a sync group to an active **sync tombstone**, guarded by etags and divergence checks | Controlled per relationship by **delete policy** (`manual` default, `propagate` opt-in). Read-only members (local imports) and Aegis-held stores (mail archive, copy ledger rows) are never deleted |
| **Delete policy** | Per-sync-relationship setting (`manual` or `propagate`) governing whether detected hub deletions wait for admin confirmation as pending tombstones or automatically propagate to unmodified copies | Diverged copies still route through the manual **Conflict** queue under both policies |
| **Tombstone restore** | Undoing an active **sync tombstone** within its retention window by re-placing the item onto the canonical home (from the saved snapshot or a surviving member) and re-converging replicas | Transitions the tombstone to `restored` and cancels any queued delete propagation |
| **Content transport** | `/v1/services/{id}/…` for bytes and local import only | Avoid “ingest transport”; error text may say “content/ingest only” once |
| **User-defined kind (UDK)** | Schema pack under `user-kinds/` | The extension mechanism, in plain English — it publishes a **library kind**, which stays the registry axis. **Schema pack** is the on-disk artifact (file/dir). Retired: “user-defined type”, “UDT”, “type pack” |
| **Access level** | See **Data grants** | Strength of a data grant |
| **Free/busy** | The `freebusy` route: busy intervals only (no titles/attendees) | Its own grant key (`freebusy`), not a level on `events`. Sibling routes: `transactions/totals`, `places/city`, `documents/metadata` |
| **Free/busy projection** | The events copy projection on a **sync relationship** (`projection: "freebusy"`): copies placed on that member are busy blocks only — times, no title, description, attendees, or location (identity survives so re-runs match) | Not the `freebusy` **route** (the read view); not a data-grant level |

### Which “sync” is which

Keep the distinct sync concepts apart:

| Word | Means | Notes |
|------|-------|-------|
| **Sync relationship** | The durable per-(connection, Kind) pairing | What connecting data establishes; stored with the connection |
| **Sync job** | One durable queue unit of data-movement work | The mutable executor row (`sync_jobs`), not the relationship or execution history |
| **Sync operation** | One durable, append-only recorded execution (or per-target fan-out leg) of sync work | Stored in `sync_operations` (30-day default retention); records upstream effect (`read`, `write`, `delete`, `write_delete`), outcome, bounded mutation counts, and redacted summary. Distinct from a **sync job** (mutable queue row) and the **audit log** (redacted security/access trail) |
| **Sync activity** | The admin-visible history and rolled-up **sync activity summary** of recent **sync operations** over a time window (`24h` / `7d` / `30d`) | Admin-only (Maintenance → Sync & changes at `/sync`, `GET /v1/admin/sync/operations`, `GET /v1/admin/sync/summary`), separating read-only runs from external writes and deletes. Distinct from **sync maintenance** (external connector-reliability loop) and agent access topology |
| **Sync maintenance** | The connector-reliability self-repair loop | Not data-movement policy or per-execution history |
| **`sync_mode`** | Copy-ledger row marker (`full` / `optimistic`) | A field name, not a concept |
| **Mirror** | The queued explicit copy between two services (job types `mirror` / `repair`) | Retired: the one-shot `POST /v1/library/mirror` API; consistency retires into sync relationships — do not extend the pairwise copy |

A sync relationship's members converge on its **canonical home**: edits on
it (creates, renames, order) fan out to the other members. An edit on a
non-canonical member is a **conflict** for the user to accept (apply to the
canonical home, then fan out) or reject (re-converge that member).

### Why not “data type”

“Data type” reads as general development language (Go’s `type`, int/string) and
collides with the **field type** axis, whose own `type` key already lives beside
it in `internal/shared/capabilities.go` and `internal/kinds/userdefined_schema.go`. The
registry axis is already shipped as `kind` in the URL and in `LibraryKind`, so
prose follows the API. Keep the three policy nouns distinct — **data grant**
(what the user allows), **library kind** (which slice), **access level** (how
much). Do not write “kind grant”; a data grant names what is granted, not the
axis it is keyed by.

---

## Data grants (permissions and access)

| Prefer | Means | Notes |
|--------|-------|-------|
| **Data grant** | What the user does to allow an LLM agent or app to use their data — an allow rule on a **library kind** at an **access level** | Hero term for product English (`docs/configuration.md` “Data grants”, admin UI, injection). Never “kind grant” |
| **Access level** | Strength of a data grant: `none` / `read` / `write` / `read-write` | The value inside a data grant. Narrowed disclosure is its own route (`freebusy`, `places/city`, …) — the redaction level tokens are retired |
| **Data grants map** | Where **agent** data grants live (`DataGrant`, `data_grants` in aegis.json / `data_grants.json`) | |
| **Grant map** | The kind → access-level rule map a recognized key carries at request time (materialized from its `DataGrants`) | `GrantMap` in code. Uniformly deny-by-default: explicit entry → `default` → `none` |
| **App data grant** | Allow rule for a **third-party app** (scoped app token), e.g. `freebusy:read` | Do not call the one-time `aeg_grant_…` code just “a grant” |
| **Accessor** | Principal-level data grant per library kind (issue #160) | Distinct axis from data grant |
| **Client** | A caller holding one issued data grant — the owner agent key, an **external principal**, or a **third-party app** | The overview map groups clients by data grant ("what could be accessed, what is being accessed, and by who"). **Accessor** stays the permissions-editor axis (it also lists sync pipelines and services) |
| **Auth mode** | `auto` / `tailnet` / `api-key` | Who may call Aegis at all (not a data grant) |
| **Admin principal** | Admin API key or allowed tailnet user login, on the **admin listener** | Who may change policy (data grants, apps, UDK file selection); agent credentials are never admin (issue #181) |
| **External principal** | Caller holding an **invite token** (a data-scope key) | Deny-by-default grants; never admin; may be a person, backend, or another Aegis operator |
| **Invite token** | The credential issued to an external principal | Data-scope key, **hashed at rest** (`api_key_hash`, 0600) like app tokens. Minted/rotated by the admin (`/v1/admin/data-scopes`), plaintext shown once; legacy plaintext entries migrate on load |
| **Tailnet grant** | Tailscale policy rule that allows who can reach Aegis | Tailscale’s `grants` in the policy file — network layer |

One-line shape (also in `docs/configuration.md` “Data grants”): **data grants**
are the product idea; each recognized key carries its own kind → level map,
resolved deny-by-default (explicit entry → `default` → `none`); app data
grants scope third-party tokens; accessors are the principal axis.

### Tailscale alignment

Users already know Tailscale **grants** (`src` → `dst` + capabilities). Map them
like this:

| Tailscale | Aegis |
|-----------|-------|
| Grant (policy rule) | **Data grant** (product); data-grant / app scope in config |
| Network capability (`ip`) | Tailnet grant/ACL for reaching Aegis |
| Application capability (`app`) | **Data grant** on a **library route** (`freebusy:read`, `events:read`, …) |
| `ro` / `rw` (e.g. Taildrive) | `read` / `read-write` |
| Deny-by-default | Every key: an unlisted kind is `none` (the owner key ships with a permissive `default` entry). Opt-in kinds (places) need an explicit entry |

Say “data grant” for what the user allows; reserve bare **grant** for Tailscale
policy or the third-party one-time **grant code** (`aeg_grant_…`).

---

## Runtime and agent language

| Prefer | Means | Notes |
|--------|-------|-------|
| **LLM agent** (or **assistant**) | Runtime model/tool-loop that calls `/me/*` | Not the coding agent |
| **Coding agent** / **maintainer** | Automation or human editing this repo (`AGENTS.md`) | Do not call them just “agents” in product docs |
| **Pre-request hook** | `POST /v1/pre-request` instruction injection | |
| **System instructions** | English injected into the LLM request | |
| **Capabilities** / **Operations** | Admin/connector metadata of what a connector can do | Not agent discovery; provider-shaped lists are not the library API |
| **Fail-open** | Errors pass through; hook allows on parse failure | |
| **Aegis owns OAuth** | Agents never see tokens or authorize services | |

---

## Packaging and layout

| Prefer | Means | Notes |
|--------|-------|-------|
| **Hub** | `internal/core`, the wiring package: mux, auth perimeter, config, OAuth, pre-request hook | Only `main` packages import the hub. Do not use “core” for the whole of `internal/` |
| **Surface package** | One of the three audience packages: **admin** (management surface), **library** (agent data plane), **syncjobs** (background consistency) | The hub mounts their handlers; surfaces serve no listeners of their own |
| **Seam vocabulary** | The shapes two internal packages exchange to agree on a contract, plus trivial pure constructors, accessors, and predicates over them | Lives in `internal/shared`. Not domain behavior — anything resolving over stored state stays with its owner |
| **Engine** | Self-contained store or runtime behind a seam (search index, job queue, token store) | Usually a `core/` sub-package or a sub-package of the owning surface |

---

## Ops

| Prefer | Means |
|--------|-------|
| **Data directory** | Single OS app-data root for mutable state |
| **API listener** | The listener serving agent/external surfaces; publishable behind TLS under external access |
| **Admin listener** | The listener serving policy/setup surfaces; in-tailnet only, never published |
| **External access** | Deployment shape where the API listener is reachable outside the tailnet and the credential is the perimeter |
| **Hook health** | Aperture wiring diagnostics + fix strings |
| **Audit log** | Durable access log (agent, surface, decision, …) |
| **Admin map** (or **Data flow map**) | Collapsible UI topology of services → kinds → agents on Overview | |
| **Admin sign-in screen** | Minimal 401 HTML screen served on unauthenticated browser requests to admin SPA routes | Verifies the admin key inline without advertising admin API routes; API callers still get 401 JSON |

---

## Deliberate non-renames

JSON uses `data_grants` / `data_grants.json`. Other identifiers
stay stable (`canonical_for`, `sources[].canonical`, `perm_type`,
`IsAgentContentPath`, `LibraryKind`). Product rules in `AGENTS.md` are
unchanged by this glossary.

Keys that survive the “data type” → **library kind** rename, and what they now
mean in prose:

- `perm_type` (schema packs, permissions maps) — a **library kind**. The key
  keeps its name because live schema packs read it.
- `data_types` (capabilities, maturity, accessors, flow responses) and
  `types` (permissions overview) — the **kinds** of a service. JSON shapes
  stay stable; the Go identifiers behind them are now `Kind*`
  (`KindCapability`, `KindMaturity`, `KindAccess`, `KindAccessor`,
  `FlowLibraryKind`, `KindForPath`, `kindPathRules`) and
  `PermissionsOverview.Types` became `Rows`. `DataTypeCapability`,
  `TypeAccess`, and friends are gone from the Go surface — if you meet one
  in an old branch, it means **library kind**. Field-shape `Type` /
  `type` is untouched.
- **Data grant** — deliberately *not* “kind grant”. It names what is granted
  (the user's data); **library kind** names the slice it is keyed by. “Kind
  grant on the kind `tracks`” loads one word with two senses.
- **User-defined kind (UDK)** — the extension mechanism in plain English; it
  publishes a **library kind**, which stays the registry axis. Retired
  synonyms: “user-defined type”, “UDT”, “type pack”. Wire names follow the
  concept (`/v1/admin/udk`, `user_kinds_dir`), as do the on-disk names —
  `user_kinds.json`, `user-kinds/`, `AEGIS_USER_KINDS_DIR`.

---

## Data hygiene

| Prefer | Means | Notes |
|--------|-------|-------|
| **Data hygiene** | Keeping data on connected services clean and consistent (such as merging duplicate payees or duplicate contacts) through connector-declared checks and admin-approved fixes | Distinct from **convergence** (keeping copies aligned across services) and **sync maintenance** (monitoring connector reliability) |
| **Hygiene check** | One connector-declared rule-based check a user can enable and configure on a connected service to detect cleanup candidates | Owned by the service's **connector** via `HygieneProvider`, not by the hub or `syncjobs`. May be apply-capable (`can_apply: true`) or detection-only (`can_apply: false`) |
| **Cleanup opportunity** | One candidate fix produced by running an enabled **hygiene check**, stored durably until an **admin principal** approves or dismisses it | Keyed by a deterministic **fingerprint** per `(service, check_id)` so re-runs do not duplicate opportunities or resurrect dismissed ones |
| **YNAB duplicate-payee hygiene check** | The `duplicate-payees` **hygiene check** declared on the `ynab` connected service over the `transactions` library kind | Detects duplicate payees within each YNAB plan and merges approved duplicates natively in YNAB while excluding transfer and system payees; agent library reads stay read-only on `/me/transactions` |
| **Contacts duplicate hygiene check** | The `duplicate-contacts` **hygiene check** declared on contact-capable connected services (`google`, `microsoft-contacts`, `dav-contacts`) over the `contacts` library kind | Detects duplicate contact cards within a single connected address book (with `high` vs `review` confidence tiers and a merged contact preview) and applies approved merges with etag protection while keeping `/me/contacts` read-only for agents |

See [`data-hygiene.md`](data-hygiene.md) for the seam contract, single-service-first scope, admin-only write perimeter, and read-only posture.
