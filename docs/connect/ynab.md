# YNAB

Live budget data from the [YNAB API](https://api.ynab.com). Auth is a Personal
Access Token on the service (or a stored OAuth token):

```json
{
  "id": "ynab",
  "name": "YNAB",
  "endpoint": "https://api.ynab.com/v1",
  "headers": {"Authorization": "Bearer <your-ynab-personal-access-token>"}
}
```

The connector lists budgets → accounts → transactions and maps YNAB milliunits
to signed decimal strings (`-45670` → `"-45.67"`). Payee becomes `merchant`;
parent + split category names become `category[]` (YNAB's placeholder
`"Split"` is dropped). Splits contribute **categories only** — the parent
amount is not redistributed. `import_id` becomes `entity_id` when present, and
`payee_id` and `category_id` are recorded in `extra` / `sources[].extra` when
present without altering the neutral `Transaction` wire shape or
`/me/transactions/items` account redaction.

Agent data is the unified library:

```
GET /me/transactions
```

YNAB budget/account/transaction proxy paths are not agent API, and YNAB remains
strictly read-only on `/me/transactions` and `/v1/services/ynab/*`.

---

## API paths (plans and budgets)

YNAB's v1 API accepts both `/plans/{plan_id}/…` and legacy `/budgets/{budget_id}/…`
paths. Payee listing and data-hygiene operations call `/plans` and
`/plans/{plan_id}/payees` first and fall back to `/budgets` and
`/budgets/{budget_id}/payees` on `404` or `405` so configured custom endpoints
and mocks using either convention work seamlessly.

---

## Data hygiene: YNAB duplicate-payee hygiene check

The `ynab` connector declares the **YNAB duplicate-payee hygiene check**
(`duplicate-payees` on service `ynab`, kind `transactions`) through Aegis's
connector-declared data-hygiene seam (see [`../data-hygiene.md`](../data-hygiene.md)).
It works as a single-service check even when `ynab` is the only connected
`transactions` service. Hygiene configuration, check runs, and approvals live
strictly on the in-tailnet admin surface (`/hygiene` and `/v1/admin/hygiene/*`)
and are never exposed to LLM agents.

### Detection and rules

Detection lists configured plans/budgets (bounded to 5 plans), fetches payees
and non-deleted transactions per plan, counts transactions per `payee_id`, and
clusters likely duplicate payees within each plan. Each duplicate group emits
one **cleanup opportunity** proposing a default canonical payee (preferring the
payee with the most transactions, breaking ties by cleanest and shortest display
name), listing every payee's name, transaction count, and `app.ynab.com` link.

Configurable rules on the check:

| Rule | Type | Default | Description |
|------|------|---------|-------------|
| `strip_bank_prefixes` | `bool` | `true` | Strip common bank/card processor prefixes and suffixes (e.g. `SQ *`, `TST*`, `PAYPAL *`, trailing store numbers / corporate suffixes / processor words) before comparing payee names |
| `min_similarity` | `int` (1–100) | `85` | Conservative similarity threshold when clustering near-matches (`100` requires an exact normalized or folded match) |
| `min_transactions` | `int` (≥ 0) | `1` | Ignore unused stray payees below this transaction count |
| `ignore_payees` | `string[]` | `[]` | Payee names (case-insensitive) or payee IDs to exclude from duplicate suggestions |

Deleted payees, **transfer payees** (`transfer_account_id` set, or YNAB's
`Transfer : …` naming convention), and YNAB **system payees**
(`Starting Balance`, `Manual Balance Adjustment`) are excluded from both
detection and apply.

### Merging payees and optional display-name cleanup

When an admin explicitly approves a reviewed cleanup opportunity, Aegis verifies
live payee metadata against transfer and system payee rules and merges each
duplicate payee into the chosen canonical payee via YNAB's native consolidation
endpoint:

```http
DELETE /plans/{plan_id}/payees/{duplicate_payee_id}?replacement_payee_id={canonical_payee_id}
```

(Falling back to `/budgets/{budget_id}/payees/…` on `404`/`405`.) YNAB
atomically moves transactions, scheduled transactions, rename rules, and
locations onto the canonical payee in a single call. Upstream `404` responses
are handled idempotently when a payee was already deleted or merged directly in
YNAB, and `429` responses surface `Retry-After` backoff with resumable partial
progress. If the operator supplies a custom clean display name for the canonical
payee on approval (or in the opportunity payload), Aegis renames it via:

```http
PATCH /plans/{plan_id}/payees/{canonical_payee_id}
```

(Falling back to `/budgets/{budget_id}/payees/{canonical_payee_id}`.) Successful
applies automatically invalidate cached `transactions` library and `ynab`
service views.

### Credential scope

- **Detection** works with any valid YNAB Personal Access Token or OAuth token
  that can read plans, payees, and transactions.
- **Apply** requires a token with write permission. A read-only token fails
  cleanly as a terminal apply error with an actionable message; detection and
  agent library reads (`GET /me/transactions`) remain unaffected and read-only.
