# 0016 — The foundation ships a generic `auth.ContextWithOrg` for background workers

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 16** (from the media design, marked BLOCKING); `e-commerce-api/auth/worker.go:36–50`; `e-commerce-api/db/tenant.go`

## Context

`db.WithTenantTx` reads the organization from the request context (ADR 0002) and
returns `db.ErrNoTenant` when there is none. An asynq worker has no request — it
has a task payload. Without a way to rebuild tenant context from that payload,
**no background task can run RLS-correct SQL at all**.

The media design caught this in phase 1 as a real gap in the foundation
contract, and marked it **BLOCKING on the foundation**.

## Decision

auth-tenancy's phase 2 ships `auth.ContextWithOrg(ctx, orgID, userID, role)` in
`auth/worker.go`, which rebuilds full tenant context from task-payload values,
plus `ContextFromRef` for an already-unmarshalled payload.

Item 16 required it be **generic**, not special-cased to thumbnail generation:
the deferred CSV import/export feature (wave 3) needs exactly the same thing.

## Consequences

- Background work is subject to the same RLS boundary as request work; there is
  no privileged worker path.
- The org/user/role triple must be carried in every task payload. A task that
  omits it cannot be executed — which is the intended failure mode, since the
  alternative is a task that runs untenanted.
- The deferred csv-import-export feature inherits this rather than inventing its
  own, which was the point of resolving it in the foundation.
- `db.ErrNoTenant` remains the backstop: a worker path that forgets to build
  context fails loudly at the first query.
