# 0025 — `SECURITY DEFINER` is the structural cost of `FORCE ROW LEVEL SECURITY` + a `NOBYPASSRLS` app role

- **Status:** Accepted
- **Date:** 2026-08-12
- **Traceability:** rulings **W2**, **W4**; findings **S4**, **Z1**, **Z2**, **Y4**, **T7**; `migrations/0001_foundation.sql:283–345`, `migrations/0005_import_export_jobs.sql:234–315`, `migrations/0006_billing_events.sql:121–190`; supersedes nothing, extends ADR 0002

## Context

ADR 0002 established shared-schema tenancy: every tenant table carries
`FORCE ROW LEVEL SECURITY`, and the application connects as `app_rw`, which is
`NOBYPASSRLS` and owns no tables. `app_definer` is a `NOLOGIN`, `BYPASSRLS` role
that owns nothing but the escape-hatch functions. 0001 §9 shipped **four** of
them and stated that a fifth requires a security review.

Wave 3 needed three more, and the reason was the same each time. It is worth
stating as an architectural fact rather than as three separate migration notes:

> **Under `FORCE RLS` with a `NOBYPASSRLS` app role, every operation that has no
> tenant — a reaper, a webhook, a reconciler — silently returns zero rows.**

*Silently* is the dangerous half. CSV's stale-job reaper was designed to sweep
`import_jobs` with an untenanted `db.WithTx`. That query does not error; it
returns nothing. Every crashed import would have sat at `processing` forever,
with no failure anywhere to notice. Media's sweeper escaped this only because
`media_deletions` deliberately opted out of RLS — not an option for a table the
API serves to users.

The count is now **seven**, and seven `BYPASSRLS`-capable functions is a security
surface that should be reviewed as a whole rather than one at a time.

## Decision

**Accept `SECURITY DEFINER` as the sanctioned mechanism for untenanted work, and
govern it with containment rules instead of a count.** A new definer function is
admissible only if it satisfies every one of these:

1. **No tenant argument.** No argument a caller supplies may steer *which*
   tenant's rows are affected. (A time threshold or a limit is fine.)
2. **No customer data beyond ids.** A resolver returns keys; a sweeper returns a
   count. Neither returns names, emails or content.
3. **The key must already be proven.** The caller holds it from a signed JWT, a
   just-verified credential, or a payload whose HMAC was verified before any
   database call.
4. **`REVOKE ALL … FROM PUBLIC`, `GRANT EXECUTE … TO app_rw`** — and nothing
   else.
5. **Pinned `search_path` and `STABLE` where the function only reads.**
6. **Everything after the resolution runs inside `WithTenantTxAs` /
   `RunAsTenant`.** The function discovers the tenant; it never *is* the tenant
   context.
7. **A written review in the migration**, not in a design document.

### The seven, and what each is for

| # | Function | Migration | Why it cannot be tenanted |
|---|---|---|---|
| 1 | `resolve_membership(user, org)` | 0001 | `web.Tenant` runs *before* an org context exists |
| 2 | `resolve_pending_invitation(email, token_hash)` | 0001 | Signup has no org yet |
| 3 | `accept_invitation(invitation)` | 0001 | Same |
| 4 | `list_user_organizations(user)` | 0001 | The org switcher is inherently cross-tenant |
| 5 | `csv_reap_stale(interval)` | 0005 | A reaper has no tenant; returns a count |
| 6 | `csv_due_queued(interval, int)` | 0005 | Re-enqueues lost jobs; **ids only** |
| 7 | `billing_org_for_customer(text)` | 0006 | A Stripe webhook's only identifier is a customer id |

### Two that were asked for and are not there

- **`billing_orgs_to_reconcile`.** The design wanted an untenanted work list for
  the hourly drift sweep. The reconciler now takes its work list from
  **Stripe itself** (`subscription.List`) and resolves each tenant through #7.
  Strictly better: it also catches subscriptions never recorded locally, which a
  DB-driven sweep cannot see by construction (Z1).
- **A fifth function for team-settings' public invitation lookup.**
  Team-settings needed **zero** — `WithTenantTxAs` re-enters under the
  invitation's own organization once the token is proven (Y4, T7). This is the
  first question to ask of any proposed definer: *can the tenant be established
  from something the caller already proved, and the work done inside it?*

## Alternatives considered

- **A non-RLS mapping table** (`stripe_customers(customer_id, organization_id)`),
  on the `users` / `refresh_tokens` precedent. Rejected: it duplicates state that
  already lives on `subscriptions` (two rows to keep in sync is a drift bug
  waiting), and **any** `app_rw` connection in **any** tenant context could then
  read the whole org↔customer map — a strictly larger disclosure surface than a
  function answering one key at a time.
- **Widening the policy with a session flag**, e.g.
  `USING (… OR current_setting('app.webhook', true) = 'on')`. Rejected outright:
  a tenant predicate that can be switched off by a session variable is not a
  tenant predicate.
- **Granting `BYPASSRLS` to `app_rw` for background processes.** Rejected: the
  process boundary is not the connection boundary, and it would put every
  request-serving query one bug away from unrestricted reads.
- **Opting the affected tables out of RLS**, as `media_deletions` did. Rejected
  for `import_jobs`, `export_jobs` and `subscriptions`: the API serves all three
  to users, so RLS is doing load-bearing work there.

## Consequences

- The residual exposure is explicit and bounded: an `app_rw` session can learn
  the **ids** of stale jobs across tenants (#5, #6) and can resolve a Stripe
  customer id it already possesses to an organization id (#7). Neither yields a
  readable row. `ISO-T07` asserts the second directly: called from an org A
  context, `billing_org_for_customer` returns org B's id and still reads **zero**
  of B's rows — proving it is narrow key resolution and not an RLS escape hatch.
  A partial unique index on `stripe_customer_id` guarantees it cannot return an
  arbitrary one of several organizations.
- **Every future background job will hit this same wall.** The expected order of
  attempts is: (a) re-enter under a tenant the caller already proved; (b) drive
  the work list from an external source of truth; (c) only then, a definer
  function meeting all seven rules.
- The list above is the register. It must be updated in the same commit as any
  eighth function, and the running total belongs in the migration's own review
  comment so the growth is visible at the point of change.
