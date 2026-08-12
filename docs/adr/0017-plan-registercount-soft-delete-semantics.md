# 0017 — Features declare their own quota-count semantics via `plan.RegisterCount`

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** ruling **R3**; `e-commerce-api/plan/plans.go:132–143`, `e-commerce-api/product/model.go:34`

## Context

Plan limits (ADR 0004) are enforced by `checkPlanLimit`, which needs a usage
count per resource. A naive `SELECT count(*) FROM products` is wrong for any
table with soft deletes: deleted rows would keep counting against a Free-tier
tenant's quota, and the tenant would be blocked by products they can no longer
see.

The foundation cannot know each feature's deletion semantics, so it cannot write
the query.

## Decision

The foundation exposes `plan.RegisterCount(resource, table, query)`
(`plan/plans.go:143`), letting a feature that owns a table declare how its usage
is counted. **R3 made calling it a hard obligation on the products feature**,
carried explicitly into the products phase-2 prompt: "If products does not call
it, Free-tier tenants get blocked by soft-deleted rows counting against quota."

Products registers at `product/model.go:34`.

## Consequences

- Quota counting is owned by the feature that owns the table's lifecycle, which
  is the only place that knows what "exists" means.
- The obligation is not enforced by the compiler — a feature that forgets to
  register gets a wrong count rather than a build error. Any new limited
  resource must register explicitly.
- The registration is a query string, so it must stay consistent with the table's
  RLS policy and soft-delete predicate as those evolve.
