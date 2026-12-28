# CalDAV / CardDAV (Nextcloud, iCloud, Fastmail)

One adapter family for contacts and calendars on open standards.
`dav-contacts` implements `ContactProvider` (vCard 3/4 → `Contact`);
`dav-calendar` implements `CalendarEventProvider` (iCalendar `VEVENT` →
`CalendarEvent`, with RRULE expansion in the requested window). Auth is HTTP
Basic username + app-specific password in static headers (Immich-style
credentials). Discovery walks `.well-known/carddav` / `caldav`. Aegis never
stores address-book or calendar content.

```json
{
  "id": "dav-contacts",
  "name": "DAV Contacts",
  "endpoint": "https://cloud.example.com",
  "headers": {
    "X-DAV-Username": "alice",
    "X-DAV-Password": "$ENV:DAV_APP_PASSWORD"
  },
  "canonical_for": ["contacts"],
}
```

```json
{
  "id": "dav-calendar",
  "name": "DAV Calendar",
  "endpoint": "https://cloud.example.com",
  "headers": {
    "X-DAV-Username": "alice",
    "X-DAV-Password": "$ENV:DAV_APP_PASSWORD"
  },
  "canonical_for": ["events"],
}
```

When Nextcloud (or another DAV server) is the home copy, claim
`canonical_for: ["contacts"]` / `["events"]` here and remove those keys from
Google. With both sources connected, convergence fans the kind out from the
canonical home to the other write-capable members: writes use `If-Match` /
etags so a newer remote edit is never overwritten — a member-side edit
surfaces as a conflict to accept or reject. Per-item etag watermarks land in
the copy ledger for incremental sync. Mirrored CalDAV
events feed `GET /me/freebusy`.

**iCloud** needs an app-specific password (appleid.apple.com → App-Specific
Passwords); endpoint is `https://contacts.icloud.com` /
`https://caldav.icloud.com`. Best-effort in this phase — see
[`docs/caldav-carddav.md`](../caldav-carddav.md) for Nextcloud/iCloud setup
notes and the canonical-for example.

---

## Data hygiene: Contacts duplicate hygiene check

The `dav-contacts` connector declares the **CardDAV duplicate hygiene check**
(`duplicate-contacts` on service `dav-contacts`, kind `contacts`) through
Aegis's connector-declared data-hygiene seam (see
[`../data-hygiene.md`](../data-hygiene.md)). It operates strictly on the
configured CardDAV address book, so single-service deduplication works on its
own even when CardDAV is the only connected contact service. Hygiene
configuration, check runs, and approvals live strictly on the in-tailnet admin
surface (`/hygiene` and `/v1/admin/hygiene/*`) and are never exposed to LLM
agents; `/me/contacts` remains read-only.

### Detection, rules, and merged preview

Detection lists vCards from the CardDAV address book and clusters duplicate
cards using deterministic union-find over normalized identity keys (shared
email, phone, handle, durable vCard `UID`, or opt-in guarded display name),
distinguishing `high`-confidence matches from `review`-tier name-only matches.
Each cleanup opportunity proposes a default canonical vCard (preferring
populated fields, explicit durable vCard `UID`, newest `REV` timestamp, and
cleanest display name) and displays a **merged contact preview** (union of
name, emails, phones, handles, organization, and durable `UID`) before
approval.

Configurable rules (shared across contact connectors):

| Rule | Type | Default | Description |
|------|------|---------|-------------|
| `match_emails` | `bool` | `true` | Match vCards sharing an exact normalized email address |
| `match_phones` | `bool` | `true` | Match vCards sharing an exact normalized phone number |
| `match_handles` | `bool` | `true` | Match vCards sharing an exact normalized handle or `NICKNAME` |
| `match_names` | `bool` | `false` | Opt in to guarded display-name matching for vCards without a shared email, phone, or handle (marked for review) |
| `require_organization_on_name` | `bool` | `true` | When `match_names` is enabled, require both vCards to share a non-empty organization so distinct people with the same name stay separate |

### Applying merges, If-Match etags, credentials, and drift

Approved opportunities update the canonical vCard via `PUT` with `If-Match`
etag (`PutContact`) and delete superseded duplicate vCard(s) via `DELETE` with
`If-Match` etag (`DeleteContact`) so a newer remote edit aborts cleanly (`412` /
`409`) instead of losing data. Upstream `404` / `410` deletions are handled
idempotently. Successful applies invalidate cached `contacts` library and
`dav-contacts` service views.

- **Credentials.** Detection and `GET /me/contacts` require valid CardDAV Basic
  credentials (`X-DAV-Username` / `X-DAV-Password` or app-specific password).
  Applying merges requires write permissions on the CardDAV account; read-only
  credentials (`403 Forbidden` on `PUT` or `DELETE`) fail cleanly as a terminal
  error with actionable guidance while detection and `/me/contacts` reads stay
  unaffected.
- **Sync-group drift.** Merging or deleting a vCard on a CardDAV server mutates
  CardDAV only; read-only or non-delete-propagating sync members may drift out
  of sync until delete propagation lands — visible through existing copy
  freshness and convergence status.

