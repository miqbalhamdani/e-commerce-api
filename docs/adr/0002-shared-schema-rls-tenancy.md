# 0002 — Shared-schema multi-tenancy: RLS, `WithTenantTx`, and the `app_definer` role

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** rulings **R1** and **R2**; `e-commerce-api/migrations/0001_foundation.sql` (§9 SECURITY DEFINER block, lines 24–49, 277–336); `e-commerce-api/db/tenant.go`; `docs/design/auth-tenancy-contract.md` §1; test suite ISO-T01..T07

## Context

All tenants share one schema. Isolation is enforced in the database by
`FORCE ROW LEVEL SECURITY` on every tenant table plus a per-transaction
`app.current_org` setting, applied by `db.WithTenantTx`. `db.ErrNoTenant` is a
sentinel in the `db` package so `db` never imports `web` (R4 — that would be an
import cycle), which means a store cannot silently run untenanted.

Two things do not fit that model. `accept_invitation` and
`list_user_organizations` are inherently cross-tenant: the org-switcher array in
`GET /auth/me` must read memberships across organizations, which no tenant
policy can serve. And because `FORCE ROW LEVEL SECURITY` subjects even the table
owner to RLS, a `SECURITY DEFINER` function owned by `app_owner` would have
returned zero rows.

## Decision

**R1 — four `SECURITY DEFINER` functions, not two.** `accept_invitation` and
`list_user_organizations` join the original two. RLS forces it.

**R2 — a new role `app_definer`.** It is `NOLOGIN`, `BYPASSRLS`, owns nothing
but those four functions, and holds only the narrow grants they need
(`SELECT, UPDATE ON memberships, invitations`; `SELECT ON organizations`).
`app_rw` is unchanged and still `NOBYPASSRLS`, asserted by ISO-T07.

A bug found during phase 2: `app_definer` needs `CREATE` on schema `public`, not
just `USAGE`, or migration 0001 fails outright.

## Consequences

- The BYPASSRLS blast radius is bounded by construction: the role owns no tables
  and cannot log in. Containment is the point, not the privilege.
- Every cross-tenant read is a named, reviewable function rather than an
  application-level convention. Adding a fifth needs a new ADR-level decision.
- Background jobs need the same tenant context, which the worker helper supplies
  (see ADR 0016).
- ISO-T07 will fail loudly if anyone grants BYPASSRLS to `app_rw`.

## Alternatives considered

- **Widen the memberships RLS policy** so the org-switcher works under the normal
  tenant path. Rejected in R1 as strictly worse: it loosens the steady-state
  policy for every request in order to serve one endpoint.
