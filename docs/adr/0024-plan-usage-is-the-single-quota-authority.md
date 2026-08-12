# 0024 — `plan.Usage` is the single authority for quota numbers; the catalog total is a different measure on purpose

- **Status:** Accepted
- **Date:** 2026-08-12
- **Traceability:** ruling **W1**; dashboard finding **G2**; design outcomes **D3**, **D4**, **D5**; `e-commerce-api/product/model.go:34`, `e-commerce-api/dashboard/counts.go`, `e-commerce-api/tests/dashboard_test.go:462`

## Context

Two wave-3 features arrived with directly conflicting designs for the same
number.

- **Dashboard** proposed that it owns catalog counts, that billing consumes them
  through an in-process seam (`CachedUsage`), and that the two measures differ by
  design.
- **Billing** proposed the inverse: the dashboard should derive its totals from
  `plan.Usage`, citing ADR 0017 as evidence that products had registered a
  `where deleted_at is null` soft-delete override.

**Billing's premise was checked against the code and is false.** Products
registers a *status*-based query:

```go
// product/model.go:34
plan.RegisterCount(plan.ResourceProducts, "products",
    `select count(*) from products where status <> 'archived'`)
```

No migration anywhere defines a `deleted_at` column, which matches docs/02 §2
("soft delete only where needed (`archived` status), hard delete otherwise").

The risk underneath the disagreement was real regardless of who was right about
the schema: **two different product numbers on one screen.** The dashboard's stat
card and billing's usage bar are visible within one navigation of each other, and
a user who sees "48 products" in one place and "45 of 100 used" in the other has
found a bug even when both numbers are individually correct.

## Decision

1. **`plan.Usage` is the single authority for every quota number** — usage bars,
   the BIL-T02 downgrade guard and 402 enforcement alike. Billing reads it
   directly, **in-transaction and uncached** (D4): 60 s of staleness is invisible
   on a progress bar and a genuine defect on an enforcement decision. Creation
   blocking stays `plan.CheckLimit`. **Billing writes no `count(*)` of its own.**
2. **The dashboard does not route `totals.products` through `plan.Usage`.** Its
   total is a *catalog* statistic and includes archived products; routing it
   through the quota query would hide archived rows from a screen whose own
   `products_by_status` block reports them (docs/03 §9). The two measures differ
   **legitimately**.
3. **No billing↔dashboard seam exists.** Dashboard's proposed `CachedUsage`
   export was dropped rather than managed — billing does not consume it, so
   deleting it removes the coupling instead of documenting it. Dashboard keeps
   `CountCatalog` and `InvalidateCounts` for its own use.
4. **The reconciliation is a test, not a convention.**
   `TestCatalogCountsMatchPlanUsage` asserts that the quota number stays
   *derivable* from the dashboard's own response:

   ```
   products_by_status.draft + products_by_status.active == plan.Usage()[products].Used
   ```

   Categories and users need no derivation — catalog total and quota count are
   the same `count(*)`, and the test asserts exact equality there.

## Alternatives considered

- **One number everywhere (billing's proposal).** Rejected: it silently drops
  archived products from a catalog statistic, contradicting the same response's
  by-status breakdown.
- **Dashboard exports `CachedUsage` and billing consumes it (dashboard's
  proposal).** Rejected: it introduces a feature→feature dependency in the
  direction of the money path, and caches a number that gates enforcement.
- **Leave the two measures unrelated and rely on review.** Rejected: this is the
  exact failure that produced the conflict. If products ever changes its
  registered query, nothing but a test notices.

## Consequences

- The API deliberately publishes two product counts. The by-status split is not
  cosmetic — it is the **contract that keeps the quota number derivable**, and it
  cannot be removed from `GET /dashboard/stats` without breaking that guard.
- A change to `product/model.go`'s registered count fails
  `TestCatalogCountsMatchPlanUsage` loudly instead of letting two screens
  disagree.
- The dashboard's counts cache (60 s TTL, `cache:dash:{org_id}:counts`,
  fail-open) can never leak into an enforcement decision, because enforcement
  never reads it. Correctness of the cached value comes from post-commit
  `InvalidateCounts` calls in products, categories, import and members — the TTL
  is a ceiling, not the freshness mechanism. The activity feed is not cached at
  all.
- ADR 0017 stands, but the claim that products registered a `deleted_at`
  predicate does not. Any document repeating it is stale.
