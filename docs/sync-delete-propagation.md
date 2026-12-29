# Sync delete propagation via tombstones

Sync relationships keep a library kind consistent between its **canonical home**
and the connected write-capable members in its sync group. Earlier convergence
was create-or-update only: items deleted on the canonical home stayed behind on
copies forever. Delete propagation closes that gap using durable **sync
tombstones**, explicit per-kind delete semantics, manual conflict guards, and a
bounded recovery window.

## Decision note

- **Property of:** **Aegis-internal sync metadata** — durable reconciliation
  state owned by `internal/syncjobs` (co-located in the sync SQLite database
  with `sync_jobs`, `sync_conflicts`, `sync_operations`, and `copy_ledger.db`),
  paired with kind-owned delete declarations in `internal/kinds`. Not a library
  kind, not a data grant, and not an Aegis-held data store.
- **Canonical names:** **sync tombstone** (durable record of an affirmative
  deletion on a sync group's canonical home), **delete propagation** (the sync
  job and conflict path that converges write-capable members to an affirmative
  delete), **delete policy** (`manual` default vs. `propagate` opt-in on a sync
  relationship), and **tombstone restore** (undoing a tombstone within its
  recovery window). Defined in [`glossary.md`](glossary.md).
- **Explicitly out of scope:**
  - Deletes on **read-only members** (local import stores such as Signal,
    Quicken, Timeline, and LinkedIn) and read-only kinds (`messages`,
    `transactions`, `places`, `documents`, `photos`).
  - Any deletion of **Aegis-held state** (local mail archive rows, local import
    store databases, or historical copy-ledger rows).
  - Automated delete-conflict resolution policies (delete conflicts route
    through the existing manual accept/reject queue first).
  - Agent-facing delete or tombstone endpoints under `/me/*` — all tombstone
    and delete-propagation controls stay strictly admin-only on `/v1/admin/*`.

---

## Sync tombstone shape and lifecycle

A **sync tombstone** (`sync_tombstones` SQLite table) is independent of both
the deleted upstream resource and `copy_records`. It therefore **survives the
delete it records** for the full retention window even after the item is gone
from the canonical home and every replica.

Each tombstone carries:

| Field | Purpose |
|-------|---------|
| `kind`, `source_service`, `source_id`, `entity_key`, `item_key` | Logical identity of the deleted item or synced sub-item on the canonical home |
| `subject` | Redacted human-readable label (title or name) |
| `delete_mode` | Effective mode: `entity`, `empty`, or `unsave` (declared per kind) |
| `status` | Lifecycle state: `pending`, `propagating`, `propagated`, `partial`, `restored`, `dismissed`, or `expired` |
| `source` | Who wrote the tombstone: `admin_delete`, `hub_detect`, `conflict_accept`, or `manual` |
| `snapshot` | Bounded neutral recovery snapshot (at most 64 KB of validated JSON metadata, captured before hub deletion — never tokens, OAuth secrets, or raw HTTP bodies) |
| `member_states` | Per-member propagation outcomes (`deleted`, `emptied`, `unsaved`, `conflicted`, `kept`, `skipped`, `failed`) |
| `retention_days`, `deleted_at`, `expires_at`, `restored_at` | Recovery window tracking (default **30 days**, configurable with `-sync-tombstone-retention-days` / `AEGIS_SYNC_TOMBSTONE_RETENTION_DAYS`) |

### Who writes a tombstone

1. **Explicit admin hub delete (`admin_delete` / `manual`):** An admin calls
   `POST /v1/admin/sync/tombstones` (from the admin UI or API) to delete an
   item on the canonical home (`delete_on_hub: true`) or record a tombstone for
   an already-deleted hub item. When deleting on the canonical home, Aegis
   captures the bounded neutral recovery snapshot *before* issuing the upstream
   delete, marks hub-side copy ledger rows `deleted` (never deleting ledger
   rows), and optionally enqueues `delete_propagate`.
2. **Hub-side deletion detected during sync (`hub_detect`):** When a complete,
   non-truncated, non-delta converge pass (or a freshness check on a canonical
   home copy row) observes that a previously synced item is absent from the
   canonical home, Aegis writes a tombstone (`source: "hub_detect"`). Truncated
   lists and failed reads **never** infer deletions. If the item reappears on
   the canonical home before propagation, a pending `hub_detect` tombstone is
   automatically dismissed.
3. **Accepting a member-side deletion conflict (`conflict_accept`):** When a
   member copy vanishes (`missing` conflict) and the operator chooses **Accept**,
   Aegis captures a recovery snapshot from the canonical home, deletes the item
   on the canonical home, marks the vanished member's copy row `deleted`
   (deleted on purpose, not missing), writes a tombstone, and enqueues
   `delete_propagate` for the remaining write-capable members.

### Retention and pruning

- Tombstones remain restorable until `expires_at` (`deleted_at + retention_days`).
- Worker housekeeping transitions active tombstones past `expires_at` to
  `expired` and prunes terminal (`restored`, `dismissed`, `expired`) rows older
  than the retention window. Active tombstones are never pruned.

---

## Copy-ledger freshness: `missing` vs. `deleted`

Copy ledger rows are never deleted by delete propagation. Instead, Aegis adds
the distinct copy status `deleted` (`CopyStatusDeleted = "deleted"`) alongside
`missing` (`CopyStatusMissing = "missing"`):

- **`missing`** means an item disappeared unexpectedly upstream with no active
  tombstone — freshness checks flag it and raise a `missing` conflict for
  operator review.
- **`deleted`** means the copy was deleted **on purpose** via a sync tombstone.
  - While an active tombstone exists and the member copy is absent, freshness
    stamps the row `deleted` and raises **no** `missing` conflict.
  - After a tombstone expires, rows already marked `deleted` stay `deleted`
    instead of flipping back to `missing` and generating stale conflicts weeks
    later. If the item is later restored or re-placed, upserting the copy row
    transitions it cleanly back to `in_sync`.
  - Convergence's `memberItemRefs` skips `deleted` rows so restored or newly
    created items place cleanly rather than attempting `If-Match` updates
    against deleted remote IDs.
  - `GET /me/copies` and `GET /v1/admin/sync` freshness rollups expose
    `deleted` counts separately from `missing`.

---

## Per-kind delete semantics

How each kind deletes is **kind-owned** on its `ConvergePlan.DeleteOps`
declaration in `internal/kinds`, keeping `internal/syncjobs`, `internal/admin`,
and `internal/core` free of built-in kind and provider names:

| Kind | Mode | Divergence guard | Semantics |
|------|------|------------------|-----------|
| `playlists` | `entity` (default) or `empty` | Title, item count, and order watermark | **`entity`** removes the synced member playlist (for Aegis-created copies on connectors supporting playlist deletion). **`empty`** clears the playlist's synced tracks without deleting the playlist container (useful for shared/pinned lists or connectors that only support clearing). Any rename, added track, or reorder on the member raises a `delete` conflict rather than silently destroying edits. |
| `contacts` | `entity` | ETag / `If-Match` | Deletes the member contact using both a live etag pre-check against the recorded watermark and upstream `If-Match` optimistic concurrency (`409`/`412`). A modified contact raises a `delete` conflict and is not deleted. |
| `events` | `entity` | ETag / `If-Match` | Same etag-guarded delete as contacts, including for `freebusy`-projected event copies (identity and etag survive projection). A modified event raises a `delete` conflict. |
| `tracks` | `unsave` (`item_level_only`) | Synced-item scope | Unlikes **only** the previously synced track on replicas whose connector implements unlike. Member-only likes are never touched; connectors without unlike skip cleanly. |
| `albums` | `unsave` (`item_level_only`) | Synced-item scope | Removes **only** the previously synced saved album on replicas that support unsave. Member-only saves survive untouched. |
| `artists` | `unsave` (`item_level_only`) | Synced-item scope | Unfollows **only** the previously synced artist on replicas that support unfollow. Member-only follows survive untouched. |
| `photos` | `entity` | Checksum / ETag metadata check | Deletes the member photo asset (on connectors implementing `PhotoDeleteProvider`, such as Immich) after verifying checksum/etag divergence; a modified copy raises a `delete` conflict. Soft-deletes to trash so tombstone recovery can restore natively or from a surviving copy. Tombstone snapshots store neutral metadata only, never image bytes. Read-only photo members (Google Photos Picker, Bluesky) are never deleted. |
| `messages`, `transactions`, `places`, `documents` | Not supported | — | Read-only by design (`Converge() == nil`). Rejected terminally on tombstone creation. |

---

## Propagation and the manual-conflict path

Delete propagation is **safe by default**:

1. **Per-relationship `delete_policy` (`POST /v1/admin/services/{id}/sync`):**
   - `manual` (default, also when unset): detected hub deletions create `pending`
     tombstones for operator review and never delete on members automatically.
   - `propagate` (explicit opt-in on the canonical home's sync relationship):
     detected hub deletions enqueue `delete_propagate` automatically for
     unmodified member copies while still raising manual conflicts for any
     diverged copy.
   - Optional `delete_mode` on the sync relationship overrides the kind's
     default mode (for example, setting `"delete_mode": "empty"` on playlists).
2. **Chained `delete_propagate` sync job:** Processes one eligible
   write-capable member per step, emitting concrete per-target **sync
   operations** (`effect: "delete"` for upstream deletions, `"read"` for skips,
   already-absent items, and dry runs) visible in **Sync** (`/sync`).
   - Queued or chained steps re-check tombstone status before every member: if
     the operator restored or dismissed the tombstone in the meantime, the job
     aborts immediately without deleting anything.
   - Read-only local import stores are never targets and are always skipped.
   - Dry runs (`dry_run: true`) verify eligibility and divergence without
     mutating upstream services, copy ledger rows, or conflict records.
3. **Manual-conflict path (`sync_conflicts`, field `delete`):**
   - Whenever a member copy diverged (etag mismatch, rename, reorder, or added
     playlist items), propagation halts for that member and opens a `delete`
     conflict on **Library** (`/library`) rather than overwriting it.
   - **Accept** on a `delete` conflict forces the tombstone deletion on that
     member (`Force: true`), marks its copy row `deleted`, updates the
     tombstone's `member_states`, and records a `delete` sync operation.
   - **Reject** on a `delete` conflict keeps that member's copy untouched,
     marks its member state `kept` so propagation does not re-flag it on every
     run, and records a `read` sync operation.

---

## Recovery story: undoing a propagated delete

Within the tombstone retention window (`can_restore: true`), an admin can undo
any `pending`, `propagated`, or `partial` tombstone via **Restore** in the UI or
`POST /v1/admin/sync/tombstones/{id}/restore`:

1. **Restore from tombstone snapshot (default):** Re-creates the deleted entity
   on the canonical home from the bounded neutral snapshot captured before
   deletion, marks the tombstone `restored`, and enqueues `converge` to fan the
   restored item back out to write-capable members.
2. **Re-place from a surviving member (`from_service`):** If the snapshot is
   absent (for example, an item deleted directly on the canonical home outside
   Aegis before a snapshot could be captured) or the operator prefers the copy
   on a specific member, supplying `{"from_service": "<service>"}` reads the
   surviving copy from that member and re-places it onto the canonical home.
   When `from_service` is omitted and no snapshot exists, Aegis automatically
   searches sync-group members for a surviving copy to re-place from.
3. **Already present on canonical home:** If the operator already recreated the
   item directly on the canonical home service, restore clears the tombstone
   as `restored` and enqueues `converge` to re-place onto any members where it
   had been deleted.

Pending tombstones that should not propagate can instead be **Dismissed**
(`POST /v1/admin/sync/tombstones/{id}/dismiss`), canceling the tombstone
without deleting anything upstream.

---

## Admin API and perimeter

All tombstone endpoints live strictly behind the in-tailnet **admin listener**
(`AdminMiddleware`) and return `404` on the published API listener allowlist.
LLM agents calling `/me/*` have no delete or tombstone surface.

- `GET /v1/admin/sync/tombstones` — list tombstones (`?status=`, `?kind=`,
  `?service=`, `?entity_key=`, `?include_expired=`, `?limit=`), declared
  per-kind `delete_semantics`, and configured `retention_days`.
- `POST /v1/admin/sync/tombstones` — create a tombstone (optional
  `delete_on_hub`, `delete_mode`, `propagate`, `dry_run`).
- `POST /v1/admin/sync/tombstones/{id}/propagate` — enqueue delete propagation
  (optional `dry_run`, `force_service`).
- `POST /v1/admin/sync/tombstones/{id}/restore` — restore from snapshot or
  `from_service` and enqueue convergence.
- `POST /v1/admin/sync/tombstones/{id}/dismiss` — dismiss a pending tombstone.

## Related documents

- [`glossary.md`](glossary.md) — canonical sync and conflict vocabulary
- [`sync-identity.md`](sync-identity.md) — per-kind cross-service identity ladder
- [`api.md`](api.md) — HTTP API reference
- [`configuration.md`](configuration.md) — flags, env vars, and sync configuration
- [`data-hygiene.md`](data-hygiene.md) — single-service cleanup checks (distinct from sync delete propagation)
