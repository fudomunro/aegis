# Microsoft Contacts

Microsoft 365 / Outlook.com address book over Microsoft Graph, as the `microsoft-contacts` surface.

1. Go to [Microsoft Entra admin center → App registrations](https://entra.microsoft.com/#view/Microsoft_AAD_RegisteredApps/ApplicationsListBlade)
2. New registration (single tenant, or "Accounts in any organizational directory and personal Microsoft accounts" for work + personal)
3. Add `https://your-aegis/v1/auth/microsoft-contacts/callback` as a Web redirect URI
 (register the `microsoft-calendar` callback too when using both surfaces)
4. Under **Certificates & secrets**, create a client secret and copy it
 (or leave it empty — the connection uses PKCE, so a public client works)
5. Under **API permissions**, add Microsoft Graph delegated permissions:
 `Contacts.Read`, `offline_access` (add `Contacts.ReadWrite` to sync **to**
 this service; `openid` and `profile` are optional)
6. Copy credentials into `aegis.json` (see `aegis.example.json`): one
 top-level `microsoft` connection with `"pkce": true`, and the surface's
 `oauth_scopes: ["Contacts.Read"]`
7. Authorize at `/v1/auth/microsoft-contacts/login` (shares the Microsoft
 OAuth connection with Calendar)

**Tenant admin consent.** Many work tenants block third-party apps. When
admin consent is missing the library surface reports `unauthorized` and
nothing else breaks (fail open) — ask your tenant admin to consent to the
app, or use a personal Microsoft account. Replace `common` in the
`auth_url` / `token_url` with your tenant id to restrict the login to one
tenant.

The connector lists contacts via `GET /me/contacts` and maps them to neutral
Contact values (name, emails, phones, organization) so the unified library
can merge them with Google Contacts and the other sources on the usual
identity ladder (email → phone → handle → name). Incremental sync uses
`GET /me/contacts/delta`: the resume token is recorded as the copy-ledger
watermark, deleted records the feed reports are dropped (convergence never
deletes), and expired tokens (410) restart the feed.

Agent data is the unified library:

```
GET /me/contacts
```

Contacts sync through convergence: the group's **canonical home** fans out
to the other write-capable members, one-way fan-out only — contacts that
exist only on a member survive untouched. A dry run
(`payload: {"dry_run": true}` on a `converge` job) reports matched / created /
conflicting without writing.

Contact content stays on Microsoft Graph (non-Aegis canonical). To sync
**to** Microsoft (place contacts on it) or apply duplicate-contact merges via
data hygiene, add `Contacts.ReadWrite` to the connection's scope union and
re-authorize.

---

## Data hygiene: Contacts duplicate hygiene check

The `microsoft-contacts` connector declares the **Microsoft Contacts duplicate
hygiene check** (`duplicate-contacts` on service `microsoft-contacts`, kind
`contacts`) through Aegis's connector-declared data-hygiene seam (see
[`../data-hygiene.md`](../data-hygiene.md)). It operates strictly on Microsoft
Graph's `/me/contacts` list, so single-service deduplication works on its own
even when Microsoft Contacts is the only connected contact service. Hygiene
configuration, check runs, and approvals live strictly on the in-tailnet admin
surface (`/hygiene` and `/v1/admin/hygiene/*`) and are never exposed to LLM
agents; `/me/contacts` remains read-only.

### Detection, rules, and merged preview

Detection reads `/me/contacts` and clusters duplicate cards within Microsoft
Contacts using deterministic union-find over normalized identity keys, tagging
strong email/phone/handle matches as `high` confidence and opt-in guarded
display-name matches as `review`. Each cleanup opportunity proposes a default
canonical card (preferring populated fields, newest `lastModifiedDateTime`, and
cleanest display name) and displays a **merged contact preview** (union of
name, emails, phones, handles, and organization) before approval.

Configurable rules (shared across contact connectors):

| Rule | Type | Default | Description |
|------|------|---------|-------------|
| `match_emails` | `bool` | `true` | Match cards sharing an exact normalized email address |
| `match_phones` | `bool` | `true` | Match cards sharing an exact normalized phone number |
| `match_handles` | `bool` | `true` | Match cards sharing an exact normalized handle |
| `match_names` | `bool` | `false` | Opt in to guarded display-name matching for cards without a shared email, phone, or handle (marked for review) |
| `require_organization_on_name` | `bool` | `true` | When `match_names` is enabled, require both cards to share a non-empty organization so distinct people with the same name stay separate |

### Applying merges, etag protection, and drift

Approved opportunities update the surviving canonical contact via Graph
`PATCH /me/contacts/{id}` (`If-Match: <@odata.etag>`) and delete superseded
duplicates via `DELETE /me/contacts/{id}` (`If-Match: <@odata.etag>`). Remote
`@odata.etag` drift or `412` conflicts abort cleanly without overwriting
concurrent edits, and upstream `404` deletions are handled idempotently.
Successful applies invalidate cached `contacts` library and
`microsoft-contacts` service views.

Merging or deleting a contact in Microsoft Graph mutates Microsoft Contacts
only; read-only or non-delete-propagating sync members may drift out of sync
until delete propagation lands — visible through existing copy freshness and
convergence status.

### Write scopes

- **Detection** and `GET /me/contacts` work with `Contacts.Read`.
- **Apply** requires `Contacts.ReadWrite` (or
  `https://graph.microsoft.com/Contacts.ReadWrite`) on the `microsoft`
  connection (re-authorize at `/v1/auth/microsoft-contacts/login`). If the
  connected token only carries `Contacts.Read`, apply and dry-run fail cleanly
  as a terminal error with actionable scope guidance while detection and
  `/me/contacts` reads remain unaffected.
