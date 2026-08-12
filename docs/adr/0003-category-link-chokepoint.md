# 0003 — All category linking goes through one `INSERT … SELECT` chokepoint

- **Status:** Accepted
- **Date:** 2026-08-11
- **Traceability:** cross-feature contract **item 9** (from the products design); test **ISO-T04**; `e-commerce-api/product/store.go:408` and `:751`; `e-commerce-api/tests/isolation_test.go`

## Context

RLS (ADR 0002) is the primary tenant boundary, but it does not cover every path.
**Foreign-key validation bypasses RLS on the referenced table.** A raw
`INSERT INTO product_categories (product_id, category_id, organization_id)` with
an Org B `category_id` would therefore succeed against the FK check even though
Org B's categories are invisible to Org A's queries — linking an Org A product to
an Org B category.

This is exactly what ISO-T04 tests, and RLS alone does not make it pass.

## Decision

Every write that links a product to a category goes through a single
`INSERT INTO product_categories … SELECT … FROM categories` statement whose
`SELECT` runs under the tenant's RLS policy. Rows that the tenant cannot see are
simply not selected, so the inserted count is short. A count mismatch is turned
into `INVALID_CATEGORY` / 422.

There are exactly two call sites (`product/store.go:408` create/update, `:751`
duplicate). Contract item 9 states this is "the single most important security
invariant in the products feature; phase 2 must not route around it."

Defence in depth sits underneath: `product_categories` carries a composite FK to
`categories (organization_id, id)` and to `products (organization_id, id)` — see
ADR 0007.

ISO-T04 was deliberately proven **as superuser**, executing four cross-tenant
`INSERT`s through `AdminPool` that must each fail `23503`. Run under a normal
role, RLS could have been silently credited for the pass.

## Consequences

- Two SQL statements in one package are now security-critical. Any new linking
  path (bulk edit, import, a future API) must reuse them, not write its own
  `INSERT`.
- The chokepoint gives the 422 `INVALID_CATEGORY` its meaning: "some of these
  ids are not yours or do not exist" — deliberately not distinguishing the two,
  consistent with the 404-not-403 rule in ADR 0005.
- ISO-T04's superuser framing must be preserved on any refactor, or the test
  stops proving what it claims.
