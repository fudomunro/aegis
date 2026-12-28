# Google Contacts

1. Go to [Google Cloud Console](https://console.cloud.google.com/apis/credentials)
2. Create an OAuth 2.0 Client ID (Web application)
3. Add `https://your-aegis/v1/auth/google/callback` as an authorized redirect URI
4. Enable the **People API**
5. Copy credentials into `aegis.json` (see `aegis.example.json`)

Scope: `https://www.googleapis.com/auth/contacts.readonly` for read access
(or `https://www.googleapis.com/auth/contacts` to enable applying contact merges
via data hygiene). The connector lists address-book connections via
`GET /people/me/connections` and maps them to neutral `Contact` values.
Service-local IDs are People resource names (`people/c123`).

Contacts are the first cross-type identity: `Photo.people[]` holds the same
`Contact` shape, so a person from this address book can be matched to someone
listed on a photo via email/phone/name. Google Photos itself does not currently
expose face/people labels through the public API, so photo `people[]` stays
empty until a provider supplies them — the merge path is ready.

Agent data is the unified library:

```
GET /me/contacts
```

---

## Data hygiene: Contacts duplicate hygiene check

The `google` connector declares the **Google Contacts duplicate hygiene check**
(`duplicate-contacts` on service `google`, kind `contacts`) through Aegis's
connector-declared data-hygiene seam (see [`../data-hygiene.md`](../data-hygiene.md)).
It operates strictly on the `google` service's own People connections list, so
single-service deduplication works on its own even when Google Contacts is the
only connected contact service. Hygiene configuration, check runs, and approvals
live strictly on the in-tailnet admin surface (`/hygiene` and
`/v1/admin/hygiene/*`) and are never exposed to LLM agents; `/me/contacts`
remains read-only.

### Detection, rules, and merged preview

Detection reads Google People connections and clusters duplicate cards within
Google Contacts using deterministic union-find over normalized identity keys,
distinguishing `high`-confidence matches (shared email, phone, or handle) from
`review`-tier matches (opt-in guarded display name). Each cleanup opportunity
proposes a default canonical card (preferring populated fields, newest update
timestamp, and cleanest display name) and shows a **merged contact preview**
(union of name, emails, phones, handles, and organization) before approval.

Configurable rules (shared across contact connectors):

| Rule | Type | Default | Description |
|------|------|---------|-------------|
| `match_emails` | `bool` | `true` | Match cards sharing an exact normalized email address |
| `match_phones` | `bool` | `true` | Match cards sharing an exact normalized phone number |
| `match_handles` | `bool` | `true` | Match cards sharing an exact normalized handle or nickname |
| `match_names` | `bool` | `false` | Opt in to guarded display-name matching for cards without a shared email, phone, or handle (marked for review) |
| `require_organization_on_name` | `bool` | `true` | When `match_names` is enabled, require both cards to share a non-empty organization so distinct people with the same name stay separate |

### Applying merges, etag protection, and drift

Approved opportunities update the surviving canonical card via etag-guarded
`PATCH /{resourceName}:updateContact` (`If-Match` + body `etag`) and delete
superseded duplicate resource(s) via People API `DELETE /{resourceName}`
(`DeleteGoogleContact` / `people:batchDelete`). Remote etag drift or `409`
conflicts abort cleanly without overwriting concurrent edits, and upstream `404`
deletions are handled idempotently. Successful applies invalidate cached
`contacts` library and `google` service views.

Merging or deleting a contact in Google Contacts mutates Google only; read-only
or non-delete-propagating sync members may drift out of sync until delete
propagation lands — visible through existing copy freshness and convergence
status.

### Write scopes

- **Detection** and `GET /me/contacts` work with
  `https://www.googleapis.com/auth/contacts.readonly`.
- **Apply** requires the `https://www.googleapis.com/auth/contacts` scope on
  the `google` connection (re-authorize at `/v1/auth/google/login`). If the
  connected token only carries `contacts.readonly`, apply and dry-run fail
  cleanly as a terminal error with actionable scope guidance while detection and
  `/me/contacts` reads remain unaffected.

